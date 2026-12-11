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

package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/helper"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

const chTestGen = 4242

// fakeCHHelper records the vmm helper verbs the adapter sends.
type fakeCHHelper struct {
	leafUID   uint32 // the uid the leaf answer binds (0: the request's)
	leafErr   error
	spawnErr  error
	scan      client.ScanResult
	scanErr   error
	scans     int
	removeErr error

	gotLeaf struct {
		gen    uint64
		name   string
		limits client.LeafLimits
		uid    uint32
	}
	gotSpawn  client.SpawnRequest
	dirKind   uint32 // the file type of the binding directory descriptor at the spawn
	dirFlags  int    // its access flags
	pidfd     int    // the pidfd the spawn answered
	gotRemove []string
	scanVM    string // the VM the last scan asked about
	// stdoutFlags and stderrFlags are the standard streams' status flags at
	// the spawn.
	stdoutFlags, stderrFlags int
}

func (f *fakeCHHelper) CreateVMLeaf(_ context.Context, gen uint64, name string, l client.LeafLimits, uid uint32) (client.LeafInfo, error) {
	f.gotLeaf.gen, f.gotLeaf.name, f.gotLeaf.limits, f.gotLeaf.uid = gen, name, l, uid
	if f.leafErr != nil {
		return client.LeafInfo{}, f.leafErr
	}
	b := uid
	if f.leafUID != 0 {
		b = f.leafUID
	}
	return client.LeafInfo{CgroupID: 9, VMUID: b}, nil
}

func (f *fakeCHHelper) Spawn(_ context.Context, r client.SpawnRequest) (client.Started, error) {
	f.gotSpawn = r
	f.stdoutFlags, _ = unix.FcntlInt(uintptr(r.Stdout), unix.F_GETFL, 0)
	f.stderrFlags, _ = unix.FcntlInt(uintptr(r.Stderr), unix.F_GETFL, 0)
	if len(r.Files) == 2 {
		var st unix.Stat_t
		if unix.Fstat(r.Files[1], &st) == nil {
			f.dirKind = st.Mode & unix.S_IFMT
		}
		f.dirFlags, _ = unix.FcntlInt(uintptr(r.Files[1]), unix.F_GETFL, 0)
	}
	if f.spawnErr != nil {
		return client.Started{}, f.spawnErr
	}
	// Any descriptor stands for the pidfd the caller owns.
	fd, err := unix.Open("/dev/null", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return client.Started{}, err
	}
	f.pidfd = fd
	return client.Started{PID: 4711, StartTime: 99, VMUID: r.VMUID, PidFD: fd}, nil
}

func (f *fakeCHHelper) RemoveLeaf(_ context.Context, gen uint64, k layout.Kind, name string) error {
	if gen != chTestGen || k != layout.KindVM {
		return errors.New("fake: wrong generation or kind")
	}
	f.gotRemove = append(f.gotRemove, name)
	return f.removeErr
}

func (f *fakeCHHelper) ScanVMMFor(_ context.Context, vm string) (client.ScanResult, error) {
	f.scans++
	f.scanVM = vm
	return f.scan, f.scanErr
}

// fakeCHFence is the real fence's answers.
type fakeCHFence struct {
	genErr  error
	absent  bool
	absErr  error
	killErr error
	killed  []string
}

func (f *fakeCHFence) Generation(context.Context) (uint64, error) { return chTestGen, f.genErr }
func (f *fakeCHFence) Absent(context.Context, string) (bool, error) {
	return f.absent, f.absErr
}
func (f *fakeCHFence) KillAndWait(_ context.Context, vm string) error {
	f.killed = append(f.killed, vm)
	return f.killErr
}

// fakeGate is the VM scope's spawn gate.
type fakeGate struct {
	allowErr error
	dev      uint64
}

func (g fakeGate) SpawnAllowed(string) error         { return g.allowErr }
func (g fakeGate) PoolDevice(string) (uint64, error) { return g.dev, nil }

type chHarness struct {
	h    *fakeCHHelper
	f    *fakeCHFence
	gate helper.PoolGate
	v    *chVMM
	dir  string
}

func newCHHarness(t *testing.T) *chHarness {
	t.Helper()
	x := &chHarness{h: &fakeCHHelper{pidfd: -1}, f: &fakeCHFence{}, dir: t.TempDir()}
	var st unix.Stat_t
	require.NoError(t, unix.Stat(x.dir, &st))
	x.gate = fakeGate{dev: st.Dev}
	v, err := newCHVMMOver(x.h, x.f, func() helper.PoolGate { return x.gate }, "pool-a")
	require.NoError(t, err)
	x.v = v
	return x
}

func chVMCgroup(vm string) string { return layout.ScopeCgroupPath + "/" + layout.VMsDir + "/" + vm }

// openFiles returns the spawn's serial file, log file and listening socket.
func (x *chHarness) spawnFiles(t *testing.T) chexec.VMSpawn {
	t.Helper()
	serial, err := os.Create(filepath.Join(t.TempDir(), "serial.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = serial.Close() })
	vlog, err := os.Create(filepath.Join(t.TempDir(), "vmm.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = vlog.Close() })
	sockDir, err := os.MkdirTemp("", "chs")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(sockDir, "api.sock"), Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	lf, err := ln.File()
	require.NoError(t, err)
	t.Cleanup(func() { _ = lf.Close() })
	return chexec.VMSpawn{OpID: make([]byte, 16), VMUID: "vm-a", UnixUID: 300001, VCPUs: 1, MemoryMiB: 1024,
		APIListener: lf, Serial: serial, Log: vlog, Firmware: profile.CloudHypervisorFirmwarePath,
		RootDisk: filepath.Join(x.dir, "disk.raw"), Seed: filepath.Join(x.dir, "seed.iso")}
}

func fdOpen(fd int) bool {
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	return err == nil
}

// EnsureLeaf is CREATE_LEAF kind VM with the VM record's uid, the verified
// generation and a memory limit covering the guest and the VMM; a leaf bound
// to another uid is refused.
func TestCHVMMEnsureLeaf(t *testing.T) {
	x := newCHHarness(t)
	ctx := context.Background()
	require.NoError(t, x.v.EnsureLeaf(ctx, "vm-a", 300001, 1024))
	assert.Equal(t, uint64(chTestGen), x.h.gotLeaf.gen)
	assert.Equal(t, "vm-a", x.h.gotLeaf.name)
	assert.Equal(t, uint32(300001), x.h.gotLeaf.uid)
	assert.Equal(t, uint64(1024<<20+chLeafOverheadBytes), x.h.gotLeaf.limits.MemoryMax)
	assert.Zero(t, x.h.gotLeaf.limits.PidsMax, "the configured maximum")

	x.h.leafUID = 300002
	assert.ErrorContains(t, x.v.EnsureLeaf(ctx, "vm-a", 300001, 1024), "bound to uid 300002")
	x.h.leafUID = 0

	assert.Error(t, x.v.EnsureLeaf(ctx, "vm-a", 300001, 0), "no memory")
	x.h.leafErr = errors.New("LEAF_BUSY")
	assert.ErrorIs(t, x.v.EnsureLeaf(ctx, "vm-a", 300001, 1024), x.h.leafErr)
	x.h.leafErr = nil
	x.f.genErr = vmmfence.ErrUnknown
	assert.ErrorIs(t, x.v.EnsureLeaf(ctx, "vm-a", 300001, 1024), vmmfence.ErrUnknown, "no verified scope, no leaf")
}

// Spawn is SPAWN kind VM: the serial file as standard output, the VMM log as
// standard error, the API listener and the binding directory (O_RDONLY,
// a directory), the vCPUs and memory parameters; it keeps no descriptor.
func TestCHVMMSpawn(t *testing.T) {
	x := newCHHarness(t)
	sp := x.spawnFiles(t)
	p, err := x.v.Spawn(context.Background(), sp)
	require.NoError(t, err)
	assert.Equal(t, chexec.Process{PID: 4711, StartTime: 99}, p)
	r := x.h.gotSpawn
	assert.Equal(t, "vm-a", r.VM)
	assert.Equal(t, uint32(300001), r.VMUID)
	assert.Equal(t, uint64(chTestGen), r.Gen)
	assert.Equal(t, pb.Profile_PROFILE_CLOUD_HYPERVISOR, r.Profile)
	assert.Equal(t, uint32(1), r.ProfileVersion)
	assert.Equal(t, []client.SpawnParam{{Slot: 0, Number: 1}, {Slot: 1, Number: 1024}}, r.Params)
	assert.Empty(t, r.ReservationID)
	assert.Zero(t, r.Limits)
	assert.Equal(t, int(sp.Serial.Fd()), r.Stdout)
	assert.Equal(t, int(sp.Log.Fd()), r.Stderr)
	require.Len(t, r.Files, 2)
	assert.Equal(t, int(sp.APIListener.Fd()), r.Files[0])
	assert.Equal(t, uint32(unix.S_IFDIR), x.h.dirKind, "the binding directory")
	assert.Equal(t, unix.O_RDONLY, x.h.dirFlags&unix.O_ACCMODE)
	assert.Zero(t, x.h.dirFlags&unix.O_PATH, "never O_PATH")
	assert.False(t, fdOpen(r.Files[1]), "the binding directory descriptor is closed")
	assert.False(t, fdOpen(x.h.pidfd), "the pidfd is not kept")

	x.h.spawnErr = errors.New("LEAF_BUSY")
	_, err = x.v.Spawn(context.Background(), sp)
	assert.ErrorIs(t, err, x.h.spawnErr)
	assert.False(t, fdOpen(x.h.gotSpawn.Files[1]), "closed on a refusal too")
}

// A spawn without its files, outside the binding directory, off the pool or
// not allowed by the spawn gate is refused before the helper is asked.
func TestCHVMMSpawnRefused(t *testing.T) {
	x := newCHHarness(t)
	ctx := context.Background()
	for name, mut := range map[string]func(*chexec.VMSpawn){
		"no serial":      func(s *chexec.VMSpawn) { s.Serial = nil },
		"no log":         func(s *chexec.VMSpawn) { s.Log = nil },
		"no listener":    func(s *chexec.VMSpawn) { s.APIListener = nil },
		"no vcpus":       func(s *chexec.VMSpawn) { s.VCPUs = 0 },
		"other firmware": func(s *chexec.VMSpawn) { s.Firmware = "/etc/passwd" },
		"seed elsewhere": func(s *chexec.VMSpawn) { s.Seed = "/tmp/seed.iso" },
		"data elsewhere": func(s *chexec.VMSpawn) { s.DataDisks = []string{"/tmp/data.raw"} },
		"relative root":  func(s *chexec.VMSpawn) { s.RootDisk, s.Seed = "disk.raw", "seed.iso" },
		"missing dir":    func(s *chexec.VMSpawn) { s.RootDisk, s.Seed = "/nonexistent/disk.raw", "/nonexistent/seed.iso" },
	} {
		x.h.gotSpawn = client.SpawnRequest{}
		sp := x.spawnFiles(t)
		mut(&sp)
		_, err := x.v.Spawn(ctx, sp)
		assert.Error(t, err, name)
		assert.Empty(t, x.h.gotSpawn.VM, "%s: the helper is not asked", name)
	}
	for name, g := range map[string]helper.PoolGate{
		"gate not ready":  nil,
		"gate refuses":    fakeGate{allowErr: errors.New("mount order uncovered")},
		"another device ": fakeGate{dev: 1},
	} {
		x.gate = g
		x.h.gotSpawn = client.SpawnRequest{}
		_, err := x.v.Spawn(ctx, x.spawnFiles(t))
		assert.Error(t, err, name)
		assert.Empty(t, x.h.gotSpawn.VM, "%s: the helper is not asked", name)
	}
}

// Find: an empty or absent leaf is not found (no scan); a populated leaf is
// found with the one process the scan lists in it, running as the VM's uid;
// a start in flight, no listed process, several, a process of another uid,
// or an incomplete or overflowed scan (even with one match) is an error,
// never not found.
func TestCHVMMFind(t *testing.T) {
	x := newCHHarness(t)
	ctx := context.Background()

	x.f.absent = true
	_, found, err := x.v.Find(ctx, "vm-a", 300001)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Zero(t, x.h.scans, "an empty leaf needs no scan")

	x.f.absent = false
	other := client.ScanEntry{PID: 10, StartTime: 1, Cgroup: chVMCgroup("vm-b")}
	own := client.ScanEntry{PID: 4711, StartTime: 99, UID: 300001, Cgroup: chVMCgroup("vm-a")}
	x.h.scan = client.ScanResult{VMMs: []client.ScanEntry{other, own}}
	p, found, err := x.v.Find(ctx, "vm-a", 300001)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "vm-a", x.h.scanVM, "the scan asks about this VM alone")
	assert.Equal(t, chexec.Process{PID: 4711, StartTime: 99}, p)

	for name, scan := range map[string]client.ScanResult{
		"start in flight":         {VMMs: []client.ScanEntry{{Cgroup: chVMCgroup("vm-a")}}},
		"no entry":                {VMMs: []client.ScanEntry{other}},
		"overflow":                {VMMs: []client.ScanEntry{other}, Overflow: true},
		"overflow, one match":     {VMMs: []client.ScanEntry{own}, Overflow: true},
		"VMM overflow, one match": {VMMs: []client.ScanEntry{own}, VMMsOverflow: true},
		"another uid":             {VMMs: []client.ScanEntry{{PID: 4711, StartTime: 99, UID: 300002, Cgroup: chVMCgroup("vm-a")}}},
		"root":                    {VMMs: []client.ScanEntry{{PID: 4711, StartTime: 99, UID: 0, Cgroup: chVMCgroup("vm-a")}}},
		"two processes":           {VMMs: []client.ScanEntry{own, {PID: 4712, StartTime: 100, Cgroup: chVMCgroup("vm-a")}}},
		"unknown":                 {VMMs: []client.ScanEntry{own}, Unknown: true},
		"prefix only":             {VMMs: []client.ScanEntry{{PID: 5, StartTime: 5, Cgroup: chVMCgroup("vm-a") + "x"}}},
	} {
		x.h.scan = scan
		_, found, err := x.v.Find(ctx, "vm-a", 300001)
		assert.Error(t, err, name)
		assert.False(t, found, name)
	}
	// A VM that claims no uid (0) has no VMM: a process in its leaf is
	// unknown.
	x.h.scan = client.ScanResult{VMMs: []client.ScanEntry{own}}
	_, found, err = x.v.Find(ctx, "vm-a", 0)
	assert.Error(t, err)
	assert.False(t, found)
	x.h.scan, x.h.scanErr = client.ScanResult{VMMs: []client.ScanEntry{own}}, errors.New("helper down")
	_, _, err = x.v.Find(ctx, "vm-a", 300001)
	assert.ErrorIs(t, err, x.h.scanErr)
	x.h.scanErr = nil
	x.f.absErr = vmmfence.ErrUnknown
	_, _, err = x.v.Find(ctx, "vm-a", 300001)
	assert.ErrorIs(t, err, vmmfence.ErrUnknown)
}

// Kill is the real fence's confirmed kill; Remove is REMOVE_LEAF kind VM
// with the verified generation.
func TestCHVMMKillAndRemove(t *testing.T) {
	x := newCHHarness(t)
	ctx := context.Background()
	require.NoError(t, x.v.Kill(ctx, "vm-a"))
	assert.Equal(t, []string{"vm-a"}, x.f.killed)
	x.f.killErr = vmmfence.ErrUnknown
	assert.ErrorIs(t, x.v.Kill(ctx, "vm-a"), vmmfence.ErrUnknown)

	require.NoError(t, x.v.Remove(ctx, "vm-a"))
	assert.Equal(t, []string{"vm-a"}, x.h.gotRemove)
	x.h.removeErr = errors.New("LEAF_BUSY")
	assert.ErrorIs(t, x.v.Remove(ctx, "vm-a"), x.h.removeErr)
	x.f.genErr = vmmfence.ErrUnknown
	assert.ErrorIs(t, x.v.Remove(ctx, "vm-a"), vmmfence.ErrUnknown)
	assert.Len(t, x.h.gotRemove, 2, "no removal without a verified scope")
}

// The adapter needs every dependency.
func TestCHVMMRequiresDependencies(t *testing.T) {
	g := func() helper.PoolGate { return nil }
	_, err := newCHVMMOver(nil, &fakeCHFence{}, g, "pool-a")
	assert.Error(t, err)
	_, err = newCHVMMOver(&fakeCHHelper{}, nil, g, "pool-a")
	assert.Error(t, err)
	_, err = newCHVMMOver(&fakeCHHelper{}, &fakeCHFence{}, nil, "pool-a")
	assert.Error(t, err)
	_, err = newCHVMMOver(&fakeCHHelper{}, &fakeCHFence{}, g, "")
	assert.Error(t, err)
}

// The serial and log write ends reach the helper non-blocking, as the
// executor made them: the adapter never puts them in blocking mode.
func TestCHVMMSpawnKeepsOutputsNonblocking(t *testing.T) {
	x := newCHHarness(t)
	sp := x.spawnFiles(t)
	for _, f := range []**os.File{&sp.Serial, &sp.Log} {
		r, w, err := os.Pipe() // a Go pipe: both ends non-blocking
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
		*f = w
	}
	_, err := x.v.Spawn(context.Background(), sp)
	require.NoError(t, err)
	assert.NotZero(t, x.h.stdoutFlags&unix.O_NONBLOCK, "the serial write end stays non-blocking")
	assert.NotZero(t, x.h.stderrFlags&unix.O_NONBLOCK, "the log write end stays non-blocking")
}
