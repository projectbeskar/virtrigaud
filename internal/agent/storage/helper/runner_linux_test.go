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

package helper

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// slotUID is the fake helper's slot uid (an ACL entry may name any uid; no
// privilege is needed to set it on one's own file).
const slotUID = 4242

// events records the order of the helper and fence calls.
type events struct {
	mu  sync.Mutex
	log []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, s)
}

func (e *events) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.log...)
}

// index returns the position of the first event with prefix p, or -1.
func (e *events) index(p string) int {
	for i, s := range e.list() {
		if strings.HasPrefix(s, p) {
			return i
		}
	}
	return -1
}

// workload is a simulated workload: it gets the profile descriptors and the
// stdout and stderr write ends (its own copies) and returns its exit status.
type workload func(files []int, stdout, stderr *os.File) int32

// fakeHelper is the vmm helper's slot, spawn, wait and leaf verbs.
type fakeHelper struct {
	t        *testing.T
	ev       *events
	run      workload
	spawnErr error
	// block makes Wait wait for ctx instead of the workload.
	block bool
	// got are the last spawn request and the ACLs seen on its files.
	got      client.SpawnRequest
	aclSeen  []fsx.ACL
	modeSeen []uint32
	exit     chan int32
}

func (f *fakeHelper) ReserveSlot(_ context.Context, op []byte) (client.Slot, error) {
	f.ev.add("reserve")
	return client.Slot{UID: slotUID, ReservationID: bytes.Repeat([]byte{7}, 16), Expires: time.Now().Add(10 * time.Minute)}, nil
}

func (f *fakeHelper) Spawn(_ context.Context, r client.SpawnRequest) (client.Started, error) {
	f.ev.add("spawn")
	f.got = r
	f.aclSeen, f.modeSeen = nil, nil
	for _, fd := range r.Files {
		buf := make([]byte, 4096)
		n, err := unix.Fgetxattr(fd, fsx.XattrACLAccess, buf)
		var a fsx.ACL
		if err == nil {
			a, _ = fsx.DecodeACL(buf[:n])
		}
		f.aclSeen = append(f.aclSeen, a)
		var st unix.Stat_t
		_ = unix.Fstat(fd, &st)
		f.modeSeen = append(f.modeSeen, st.Mode&0o7777)
	}
	if f.spawnErr != nil {
		return client.Started{}, f.spawnErr
	}
	// The workload's own copies of the descriptors, as a spawned process
	// holds them.
	dup := func(fd int) *os.File {
		n, err := unix.Dup(fd)
		if err != nil {
			f.t.Fatal(err)
		}
		return os.NewFile(uintptr(n), "dup")
	}
	stdout, stderr := dup(r.Stdout), dup(r.Stderr)
	var files []*os.File
	for _, fd := range r.Files {
		files = append(files, dup(fd))
	}
	f.exit = make(chan int32, 1)
	go func() {
		fds := make([]int, len(files))
		for i, x := range files {
			fds[i] = int(x.Fd())
		}
		code := int32(0)
		if f.run != nil {
			code = f.run(fds, stdout, stderr)
		}
		for _, x := range append(files, stdout, stderr) {
			_ = x.Close()
		}
		f.exit <- code
	}()
	return client.Started{PID: 1, SlotUID: slotUID, FilterID: "qemu-img-convert/1/x86_64/x", LandlockABI: 4, PidFD: -1}, nil
}

func (f *fakeHelper) Wait(ctx context.Context, _ []byte, _ time.Duration) (client.WaitResult, error) {
	f.ev.add("wait")
	if f.block {
		<-ctx.Done()
		return client.WaitResult{}, ctx.Err()
	}
	select {
	case code := <-f.exit:
		f.ev.add("exited")
		return client.WaitResult{Exited: true, ExitCode: code}, nil
	case <-ctx.Done():
		return client.WaitResult{}, ctx.Err()
	}
}

func (f *fakeHelper) RemoveLeaf(_ context.Context, gen uint64, k layout.Kind, name string) error {
	f.ev.add(fmt.Sprintf("remove %d %s", k, name))
	return nil
}

// fakeVMM is the fence's kill verbs; at each kill it records whether the
// watched files still carried an access ACL.
type fakeVMM struct {
	ev    *events
	files []string
	err   error
}

func (v *fakeVMM) KillLeaf(context.Context, uint64, layout.Kind, string) error { return nil }

func (v *fakeVMM) KillHelpers(_ context.Context, _ uint64, op []byte) error {
	state := "revoked"
	for _, p := range v.files {
		if _, err := unix.Getxattr(p, fsx.XattrACLAccess, make([]byte, 4096)); err == nil {
			state = "granted"
		}
	}
	v.ev.add("kill " + state)
	return v.err
}

type source struct{ gen uint64 }

func (s source) VerifiedScope() (uint64, bool) { return s.gen, true }

func fakeCgroup2(_ int, st *unix.Statfs_t) error {
	st.Type = unix.CGROUP2_SUPER_MAGIC
	return nil
}

// harness is a runner over the fakes, on real files in a temporary
// directory.
type harness struct {
	t        *testing.T
	ev       *events
	h        *fakeHelper
	vmm      *fakeVMM
	r        *runner
	src, out *os.File
	data     []byte
}

// newHarness builds the fence (a fake scope directory), the fakes and two
// agent-owned 0600 files: a source with data and a pre-sized output.
func newHarness(t *testing.T) *harness {
	t.Helper()
	scope := filepath.Join(t.TempDir(), layout.ScopeUnit)
	for _, d := range []string{scope, filepath.Join(scope, layout.HelpersDir)} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, layout.FileEvents), []byte("populated 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var st unix.Stat_t
	if err := unix.Stat(scope, &st); err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	dir := t.TempDir()
	data := append(qcow2Header(3, 0, 0), bytes.Repeat([]byte("qcow2-data"), 1000)...)
	srcPath, outPath := filepath.Join(dir, "src"), filepath.Join(dir, "out")
	if err := os.WriteFile(srcPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, make([]byte, len(data)), 0o600); err != nil {
		t.Fatal(err)
	}
	// Probe ACL support on this file system.
	if err := unix.Setxattr(srcPath, fsx.XattrACLAccess, fsx.EncodeACL(fsx.ModelAFileACL(slotUID, fsx.PermR)), 0); err != nil {
		t.Skipf("no POSIX ACLs on the test file system: %v", err)
	}
	if err := unix.Removexattr(srcPath, fsx.XattrACLAccess); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(srcPath, 0o600); err != nil {
		t.Fatal(err)
	}
	vmm := &fakeVMM{ev: ev, files: []string{srcPath, outPath}}
	fence, err := vmmfence.NewScope(vmmfence.ScopeOptions{VMM: vmm, Source: source{gen: st.Ino},
		OpenScope: func() (cgroupfs.Dir, error) { return cgroupfs.Open(scope, cgroupfs.Options{Statfs: fakeCgroup2}) }})
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHelper{t: t, ev: ev}
	r, err := newRunner(h, hs0Gate, fence, osFileOps())
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(srcPath) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(outPath, os.O_RDWR, 0) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close(); _ = out.Close() })
	return &harness{t: t, ev: ev, h: h, vmm: vmm, r: r, src: src, out: out, data: data}
}

// convert is a simulated conversion: it copies fd 3 into fd 4 and prints a
// line on stdout.
func convert(files []int, stdout, _ *os.File) int32 {
	buf := make([]byte, 1<<16)
	var off int64
	for {
		n, err := unix.Pread(files[0], buf, off)
		if n > 0 {
			if _, werr := unix.Pwrite(files[1], buf[:n], off); werr != nil {
				return 1
			}
			off += int64(n)
		}
		if err != nil || n == 0 {
			break
		}
	}
	_, _ = stdout.WriteString("converted\n")
	return 0
}

func (hs *harness) convertRequest() Request {
	return Request{OpID: [16]byte{1, 2, 3}, Pool: testGatePool, Workload: QemuImgConvert, Format: "qcow2", Source: hs.src, Output: hs.out,
		OutputSize: uint64(len(hs.data))}
}

// assertAgentOnly fails unless f has no access ACL, mode 0600 and the
// agent's ownership.
func assertAgentOnly(t *testing.T, f *os.File) {
	t.Helper()
	fd := int(f.Fd())
	if _, err := unix.Fgetxattr(fd, fsx.XattrACLAccess, make([]byte, 4096)); !errors.Is(err, unix.ENODATA) {
		t.Errorf("%s still carries an access ACL (%v)", f.Name(), err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	if st.Mode&0o7777 != 0o600 || int(st.Uid) != os.Geteuid() {
		t.Errorf("%s is mode %o owned by %d", f.Name(), st.Mode&0o7777, st.Uid)
	}
}

// TestRunConvertACLLifecycle: the runner reserves the slot, sets the exact
// slot ACLs (read-only on the source, read-write on the output, the owning
// group and others nothing, no default ACL), spawns the convert profile with
// the source and output in order, waits, then removes the ACLs and resets
// the mode to 0600 before the leaf is released and before Run returns.
func TestRunConvertACLLifecycle(t *testing.T) {
	hs := newHarness(t)
	hs.h.run = convert
	res, err := hs.r.Run(context.Background(), hs.convertRequest())
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "converted\n" || res.ExitCode != 0 || res.LandlockABI != 4 {
		t.Errorf("result %+v", res)
	}
	got := hs.h.got
	if got.Profile != pb.Profile_PROFILE_QEMU_IMG_CONVERT || got.ProfileVersion != 1 || len(got.Files) != 2 ||
		got.Files[0] != int(hs.src.Fd()) || got.Files[1] != int(hs.out.Fd()) {
		t.Fatalf("spawn %+v", got)
	}
	if len(got.Params) != 2 || !got.Params[0].IsEnum || got.Params[0].Enum != 0 || got.Params[1].Number != uint64(len(hs.data)) {
		t.Errorf("params %+v", got.Params)
	}
	wantSrc := fsx.ACL{{Tag: fsx.TagUserObj, Perm: fsx.PermR | fsx.PermW}, {Tag: fsx.TagUser, Perm: fsx.PermR, ID: slotUID},
		{Tag: fsx.TagGroupObj}, {Tag: fsx.TagMask, Perm: fsx.PermR}, {Tag: fsx.TagOther}}
	wantOut := fsx.ACL{{Tag: fsx.TagUserObj, Perm: fsx.PermR | fsx.PermW}, {Tag: fsx.TagUser, Perm: fsx.PermR | fsx.PermW, ID: slotUID},
		{Tag: fsx.TagGroupObj}, {Tag: fsx.TagMask, Perm: fsx.PermR | fsx.PermW}, {Tag: fsx.TagOther}}
	if !hs.h.aclSeen[0].Equal(wantSrc) || !hs.h.aclSeen[1].Equal(wantOut) {
		t.Errorf("ACLs at spawn: %v and %v", hs.h.aclSeen[0], hs.h.aclSeen[1])
	}
	if hs.h.modeSeen[0] != 0o640 || hs.h.modeSeen[1] != 0o660 {
		t.Errorf("modes at spawn %o, %o (the group bits are the mask)", hs.h.modeSeen[0], hs.h.modeSeen[1])
	}
	for _, f := range []*os.File{hs.src, hs.out} {
		assertAgentOnly(t, f)
		if _, err := unix.Fgetxattr(int(f.Fd()), fsx.XattrACLDefault, make([]byte, 64)); err == nil {
			t.Errorf("%s carries a default ACL", f.Name())
		}
	}
	gotOut, err := os.ReadFile(hs.out.Name())
	if err != nil || !bytes.Equal(gotOut, hs.data) {
		t.Errorf("output %d bytes, %v", len(gotOut), err)
	}
	ev := hs.ev.list()
	want := []string{"reserve", "spawn", "wait", "exited", "kill revoked", "remove 1 01020300000000000000000000000000"}
	if strings.Join(ev, ",") != strings.Join(want, ",") {
		t.Errorf("events %v, want %v (the ACLs removed before the slot is released)", ev, want)
	}
}

// TestRunInfo: the info profile takes the source alone, its stdout is
// capped, and the source returns to agent-only access.
func TestRunInfo(t *testing.T) {
	hs := newHarness(t)
	big := bytes.Repeat([]byte("x"), InfoStdoutCap+1000)
	hs.h.run = func(_ []int, stdout, _ *os.File) int32 { _, _ = stdout.Write(big); return 0 }
	res, err := hs.r.Run(context.Background(), Request{OpID: [16]byte{9}, Pool: testGatePool, Workload: QemuImgInfo, Format: "qcow2", Source: hs.src})
	if err != nil {
		t.Fatal(err)
	}
	if hs.h.got.Profile != pb.Profile_PROFILE_QEMU_IMG_INFO || len(hs.h.got.Files) != 1 || len(hs.h.got.Params) != 1 {
		t.Fatalf("spawn %+v", hs.h.got)
	}
	if len(res.Stdout) != InfoStdoutCap {
		t.Errorf("stdout %d bytes, want the cap %d", len(res.Stdout), InfoStdoutCap)
	}
	assertAgentOnly(t, hs.src)
}

// TestRunWorkloadFailure: a non-zero exit is ErrWorkloadFailed; the files
// are still returned to agent-only access and the leaf released.
func TestRunWorkloadFailure(t *testing.T) {
	hs := newHarness(t)
	hs.h.run = func(_ []int, _, stderr *os.File) int32 { _, _ = stderr.WriteString("boom\n"); return 1 }
	res, err := hs.r.Run(context.Background(), hs.convertRequest())
	if !errors.Is(err, ErrWorkloadFailed) || res.ExitCode != 1 || string(res.Stderr) != "boom\n" {
		t.Fatalf("%v, %+v", err, res)
	}
	assertAgentOnly(t, hs.src)
	assertAgentOnly(t, hs.out)
	if hs.ev.index("kill revoked") < 0 || hs.ev.index("remove") < 0 {
		t.Errorf("events %v", hs.ev.list())
	}
}

// TestRunCancelledKillsFirst: a run whose context ends before the workload
// exited kills the helper leaf while the files are still granted (the
// workload may hold them), then revokes the access.
func TestRunCancelledKillsFirst(t *testing.T) {
	hs := newHarness(t)
	hs.h.block = true
	ctx, cancel := context.WithCancel(context.Background())
	hs.h.run = func([]int, *os.File, *os.File) int32 { cancel(); return 0 }
	_, err := hs.r.Run(ctx, hs.convertRequest())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if hs.ev.index("kill granted") < 0 || hs.ev.index("kill revoked") >= 0 {
		t.Errorf("events %v: the kill must come before the revocation, once", hs.ev.list())
	}
	assertAgentOnly(t, hs.src)
	assertAgentOnly(t, hs.out)
}

// TestRunKillFailureIsResidue: when the kill of a still-running workload
// fails, the run reports ErrACLResidue (the output must be discarded), and
// the access is revoked anyway.
func TestRunKillFailureIsResidue(t *testing.T) {
	hs := newHarness(t)
	hs.h.block = true
	hs.vmm.err = errors.New("helper gone")
	ctx, cancel := context.WithCancel(context.Background())
	hs.h.run = func([]int, *os.File, *os.File) int32 { cancel(); return 0 }
	_, err := hs.r.Run(ctx, hs.convertRequest())
	if !errors.Is(err, ErrACLResidue) {
		t.Fatalf("%v", err)
	}
	assertAgentOnly(t, hs.src)
}

// TestRunSpawnFailure: a refused spawn still releases the slot and leaf and
// revokes the access.
func TestRunSpawnFailure(t *testing.T) {
	hs := newHarness(t)
	hs.h.spawnErr = errors.New("SPAWN_FAILED")
	if _, err := hs.r.Run(context.Background(), hs.convertRequest()); err == nil || !strings.Contains(err.Error(), "SPAWN_FAILED") {
		t.Fatalf("%v", err)
	}
	assertAgentOnly(t, hs.src)
	assertAgentOnly(t, hs.out)
	if hs.ev.index("kill") < 0 || hs.ev.index("remove") < 0 {
		t.Errorf("events %v", hs.ev.list())
	}
}

// TestRunResidueRefused: if the access ACL cannot be removed, the mode
// cannot be reset, or an ACL is still read back, the run is ErrACLResidue
// even though the workload succeeded.
func TestRunResidueRefused(t *testing.T) {
	for name, mutate := range map[string]func(o *fileOps){
		"remove fails": func(o *fileOps) { o.removeACL = func(int) error { return unix.EIO } },
		"fchmod fails": func(o *fileOps) { o.fchmod = func(int, uint32) error { return unix.EROFS } },
		"ACL still read back": func(o *fileOps) {
			real := o.getACL
			granted := false
			o.getACL = func(fd int) ([]byte, error) {
				b, err := real(fd)
				if err == nil {
					granted = true
				}
				if errors.Is(err, fsx.ErrNoAttr) && granted {
					return fsx.EncodeACL(fsx.ModelAFileACL(slotUID, fsx.PermR)), nil
				}
				return b, err
			}
		},
		"mode still open": func(o *fileOps) { o.fchmod = func(fd int, _ uint32) error { return unix.Fchmod(fd, 0o640) } },
	} {
		t.Run(name, func(t *testing.T) {
			hs := newHarness(t)
			hs.h.run = convert
			ops := osFileOps()
			mutate(&ops)
			hs.r.ops = ops
			if _, err := hs.r.Run(context.Background(), hs.convertRequest()); !errors.Is(err, ErrACLResidue) {
				t.Fatalf("%v, want ErrACLResidue", err)
			}
		})
	}
}

// TestRunRefusesBadRequests: an unknown workload, a missing or extra file,
// a file the profile's access mode does not match, a file that grants the
// group or others, a hard-linked file, a format or size outside the profile
// are refused before any slot is reserved.
func TestRunRefusesBadRequests(t *testing.T) {
	hs := newHarness(t)
	open := func(path string, flag int) *os.File {
		f, err := os.OpenFile(path, flag, 0) // #nosec G304 -- a test file
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	dir := t.TempDir()
	wide := filepath.Join(dir, "wide")
	if err := os.WriteFile(wide, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wide, 0o644); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(dir, "linked")
	if err := os.WriteFile(linked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(linked, linked+"2"); err != nil {
		t.Fatal(err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	base := hs.convertRequest()
	for name, mutate := range map[string]func(r *Request){
		"unknown workload":     func(r *Request) { r.Workload = 9 },
		"no source":            func(r *Request) { r.Source = nil },
		"no output":            func(r *Request) { r.Output = nil },
		"output read-only":     func(r *Request) { r.Output = open(hs.out.Name(), os.O_RDONLY) },
		"source read-write":    func(r *Request) { r.Source = open(hs.src.Name(), os.O_RDWR) },
		"source group-read":    func(r *Request) { r.Source = open(wide, os.O_RDONLY) },
		"source hard-linked":   func(r *Request) { r.Source = open(linked, os.O_RDONLY) },
		"source a pipe":        func(r *Request) { r.Source = pr },
		"source is the output": func(r *Request) { r.Source = open(hs.out.Name(), os.O_RDONLY) },
		"format raw":           func(r *Request) { r.Format = "raw" },
		"size zero":            func(r *Request) { r.OutputSize = 0 },
		"size past the cap":    func(r *Request) { r.OutputSize = profile.MaxQemuImgOutputBytes + 1 },
		"info with an output":  func(r *Request) { r.Workload = QemuImgInfo },
	} {
		t.Run(name, func(t *testing.T) {
			r := base
			mutate(&r)
			n := len(hs.ev.list())
			if _, err := hs.r.Run(context.Background(), r); !errors.Is(err, ErrBadRequest) {
				t.Fatalf("%v, want ErrBadRequest", err)
			}
			if len(hs.ev.list()) != n {
				t.Errorf("a refused request reached the helper: %v", hs.ev.list()[n:])
			}
		})
	}
}

// TestRunnerRequiresFence: a runner is built only next to the real fence;
// without it (or without the helper) New refuses.
func TestRunnerRequiresFence(t *testing.T) {
	h := &fakeHelper{t: t, ev: &events{}}
	if _, err := New(h, hs0Gate, nil); !errors.Is(err, ErrNoFence) {
		t.Errorf("without a fence: %v", err)
	}
	if _, err := New(h, hs0Gate, &vmmfence.Scope{}); !errors.Is(err, ErrNoFence) {
		t.Errorf("with a zero fence: %v", err)
	}
	fence, err := vmmfence.NewScope(vmmfence.ScopeOptions{VMM: &fakeVMM{ev: &events{}}, Source: source{gen: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(nil, hs0Gate, fence); !errors.Is(err, ErrNoHelper) {
		t.Errorf("without a helper: %v", err)
	}
	if _, err := New(h, nil, fence); !errors.Is(err, ErrNoGate) {
		t.Errorf("without a gate: %v", err)
	}
	if _, err := New(h, hs0Gate, fence); err != nil {
		t.Fatal(err)
	}
}

// TestNewTakesTheRealFenceByType: New's fence parameter is *vmmfence.Scope,
// not the Fence interface, so neither vmmfence.Unknown nor vmmfence.Dev can
// be passed.
func TestNewTakesTheRealFenceByType(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "runner_linux.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "New" || fn.Recv != nil {
			continue
		}
		found = true
		params := fn.Type.Params.List
		last := params[len(params)-1]
		star, ok := last.Type.(*ast.StarExpr)
		if !ok {
			t.Fatalf("New's fence parameter is not a pointer")
		}
		sel, ok := star.X.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Scope" {
			t.Errorf("New's fence parameter is not *vmmfence.Scope")
		}
	}
	if !found {
		t.Fatal("no New")
	}
}

// qcow2Header is a minimal qcow2 header of version v with a backing file
// offset and incompatible feature bits.
func qcow2Header(v uint32, backing uint64, incompatible uint64) []byte {
	h := make([]byte, qcow2HeaderV3Bytes)
	binary.BigEndian.PutUint32(h[0:], qcow2Magic)
	binary.BigEndian.PutUint32(h[4:], v)
	binary.BigEndian.PutUint64(h[8:], backing)
	if backing != 0 {
		binary.BigEndian.PutUint32(h[16:], 9)
	}
	binary.BigEndian.PutUint64(h[72:], incompatible)
	binary.BigEndian.PutUint32(h[100:], qcow2HeaderV3Bytes)
	return h
}

// withCrypt sets a header's crypt_method.
func withCrypt(h []byte, method uint32) []byte {
	binary.BigEndian.PutUint32(h[32:], method)
	return h
}

// TestRunRefusesSourceHeader: a source that is not a qcow2 image of a known
// version, whose header names a backing file or an external data file, is
// encrypted (a crypt method other than none), is marked dirty or corrupt, or
// has an incompatible feature bit qemu does not know, is refused before the
// helper is asked anything.
func TestRunRefusesSourceHeader(t *testing.T) {
	for name, header := range map[string][]byte{
		"backing file":        qcow2Header(3, 0x200, 0),
		"backing file (v2)":   qcow2Header(2, 0x200, 0),
		"external data file":  qcow2Header(3, 0, qcow2ExternalData),
		"dirty":               qcow2Header(3, 0, qcow2Dirty),
		"corrupt":             qcow2Header(3, 0, qcow2Corrupt),
		"unknown feature":     qcow2Header(3, 0, 1<<5),
		"encrypted (AES)":     withCrypt(qcow2Header(3, 0, 0), 1),
		"encrypted (LUKS v2)": withCrypt(qcow2Header(2, 0, 0), 2),
		"version 4":           qcow2Header(4, 0, 0),
		"not qcow2":           []byte("this is a raw image, not a qcow2 one ......................................................."),
		"truncated v3 header": qcow2Header(3, 0, 0)[:80],
	} {
		t.Run(name, func(t *testing.T) {
			hs := newHarness(t)
			if err := os.WriteFile(hs.src.Name(), header, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := hs.r.Run(context.Background(), hs.convertRequest())
			if !errors.Is(err, ErrSourceRefused) {
				t.Fatalf("%v, want ErrSourceRefused", err)
			}
			if ev := hs.ev.list(); len(ev) != 0 {
				t.Errorf("a refused source reached the helper: %v", ev)
			}
		})
	}
}

// TestRunRevokesModeBeforeACL: the revocation resets the mode while the ACL
// is still present (which empties the mask), and only then removes the ACL:
// at no point after the run do the group bits carry the old mask.
func TestRunRevokesModeBeforeACL(t *testing.T) {
	hs := newHarness(t)
	hs.h.run = convert
	ops := osFileOps()
	real := ops.removeACL
	var modes []uint32
	ops.removeACL = func(fd int) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		modes = append(modes, st.Mode&0o7777)
		return real(fd)
	}
	hs.r.ops = ops
	if _, err := hs.r.Run(context.Background(), hs.convertRequest()); err != nil {
		t.Fatal(err)
	}
	if len(modes) != 2 || modes[0] != 0o600 || modes[1] != 0o600 {
		t.Fatalf("modes when the ACLs were removed: %o, want 0600 (the mask emptied first)", modes)
	}
	assertAgentOnly(t, hs.src)
	assertAgentOnly(t, hs.out)
}

// TestRunDetectsSizeChange: a workload that extends or truncates the output
// is ErrFileChanged, even though it exited 0.
func TestRunDetectsSizeChange(t *testing.T) {
	for name, delta := range map[string]int64{"extended": 1 << 20, "truncated": -100} {
		t.Run(name, func(t *testing.T) {
			hs := newHarness(t)
			size := int64(len(hs.data))
			hs.h.run = func(files []int, _, _ *os.File) int32 {
				if err := unix.Ftruncate(files[1], size+delta); err != nil {
					return 1
				}
				return 0
			}
			if _, err := hs.r.Run(context.Background(), hs.convertRequest()); !errors.Is(err, ErrFileChanged) {
				t.Fatalf("%v, want ErrFileChanged", err)
			}
			assertAgentOnly(t, hs.out)
		})
	}
}

// TestRunWallClockCap: a workload that never exits is killed when the run's
// wall-clock bound passes, even under a context without a deadline.
func TestRunWallClockCap(t *testing.T) {
	hs := newHarness(t)
	hs.r.maxRun = 100 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	hs.h.run = func([]int, *os.File, *os.File) int32 { <-release; return 0 }
	start := time.Now()
	_, err := hs.r.Run(context.Background(), hs.convertRequest())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v, want the run's deadline", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("the run took %v", d)
	}
	if hs.ev.index("kill granted") < 0 {
		t.Errorf("events %v: the workload was not killed", hs.ev.list())
	}
	assertAgentOnly(t, hs.src)
	assertAgentOnly(t, hs.out)
}
