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

package server

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

const testOp = "0123456789abcdef0123456789abcdef"

// vmmHarness is a vmm backend over a fake scope.
type vmmHarness struct {
	k   *fakeCgroupTree
	b   *vmmBackend
	gen uint64
}

func newVMMHarness(t *testing.T) *vmmHarness {
	t.Helper()
	k := newFakeCgroupTree(t)
	scope := k.scopePath()
	for _, d := range []string{scope, filepath.Join(scope, layout.AnchorDir), filepath.Join(scope, layout.HelpersDir), filepath.Join(scope, layout.VMsDir)} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		k.initDir(d)
	}
	var st unix.Stat_t
	if err := unix.Stat(scope, &st); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, nil)
	b := newVMMBackend(VMMOptions{
		OpenScope: func() (cgroupfs.Dir, error) { return k.open(scope) },
		Wait:      cgroupfs.WaitOptions{PollEvery: 5 * time.Millisecond},
	}, cfg)
	return &vmmHarness{k: k, b: b, gen: st.Ino}
}

func expectLeaf(t *testing.T, what string, o leafOutcome, s pb.Status, reason string) {
	t.Helper()
	if o.status != s || o.reason != reason {
		t.Fatalf("%s: %s/%q (%v), want %s/%q", what, o.status, o.reason, o.err, s, reason)
	}
	if !role.ValidReason(o.status, o.reason) {
		t.Errorf("%s: reason %q outside the closed set of %s", what, o.reason, o.status)
	}
}

func helperReq(name string, l *pb.LeafLimits) *pb.CreateLeaf {
	return &pb.CreateLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: name, Limits: l}
}

// TestCreateLeaf: a helper leaf is created under helpers/ with its limits
// (the configured maxima by default), idempotently.
func TestCreateLeaf(t *testing.T) {
	h := newVMMHarness(t)
	o := h.b.createLeaf(h.gen, helperReq(testOp, nil))
	expectLeaf(t, "create", o, pb.Status_OK, "")
	leaf := layout.ScopeUnit + "/" + layout.HelpersDir + "/" + testOp
	if h.k.read(t, leaf+"/"+layout.FileMemoryMax) != "2684354560" || h.k.read(t, leaf+"/"+layout.FilePidsMax) != "64" {
		t.Error("default limits not written")
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(h.k.root, leaf), &st); err != nil {
		t.Fatal(err)
	}
	if o.leaf.GetCgroupId() != st.Ino || o.leaf.GetPopulated() || o.target != layout.HelpersDir+"/"+testOp {
		t.Errorf("leaf %v target %q", o.leaf, o.target)
	}
	o = h.b.createLeaf(h.gen, helperReq(testOp, &pb.LeafLimits{MemoryMax: 1 << 30, PidsMax: 8}))
	expectLeaf(t, "again", o, pb.Status_OK, "")
	if h.k.read(t, leaf+"/"+layout.FileMemoryMax) != "1073741824" || h.k.read(t, leaf+"/"+layout.FilePidsMax) != "8" {
		t.Error("limits not re-applied")
	}
}

// TestCreateLeafRefusals: a VM leaf is not yet; bad names, kinds and
// limits above the maxima are refused before anything is created.
func TestCreateLeafRefusals(t *testing.T) {
	h := newVMMHarness(t)
	expectLeaf(t, "vm", h.b.createLeaf(h.gen, &pb.CreateLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-1"}), pb.Status_NOT_YET, role.ReasonLeafKindVM)
	if _, err := os.Stat(filepath.Join(h.k.scopePath(), layout.VMsDir, "vm-1")); err == nil {
		t.Error("a VM leaf was created")
	}
	for name, req := range map[string]*pb.CreateLeaf{
		"no kind":     {Name: testOp},
		"anchor":      helperReq("anchor", nil),
		"traversal":   helperReq("../anchor", nil),
		"upper case":  helperReq(strings.ToUpper(testOp), nil),
		"short op id": helperReq(testOp[:30], nil),
	} {
		expectLeaf(t, name, h.b.createLeaf(h.gen, req), pb.Status_BAD_REQUEST, role.ReasonInvalid)
	}
	for name, l := range map[string]*pb.LeafLimits{
		"memory": {MemoryMax: 2684354561}, "pids": {PidsMax: 65}, "cpu weight": {CpuWeight: 100},
	} {
		expectLeaf(t, name, h.b.createLeaf(h.gen, helperReq(testOp, l)), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	}
	if kids, _ := os.ReadDir(filepath.Join(h.k.scopePath(), layout.HelpersDir)); countDirs(kids) != 0 {
		t.Error("a refused request created a leaf")
	}
}

func countDirs(ents []os.DirEntry) int {
	n := 0
	for _, e := range ents {
		if e.IsDir() {
			n++
		}
	}
	return n
}

// TestCreateLeafCount: the helper leaf count is capped by the
// configuration, and the kernel's descendant bound is reported the same.
func TestCreateLeafCount(t *testing.T) {
	h := newVMMHarness(t)
	h.b.cfg.Leaves.MaxHelperLeaves = 2
	for i := 0; i < 2; i++ {
		expectLeaf(t, "fill", h.b.createLeaf(h.gen, helperReq(fmt.Sprintf("%032x", i), nil)), pb.Status_OK, "")
	}
	expectLeaf(t, "over the cap", h.b.createLeaf(h.gen, helperReq(fmt.Sprintf("%032x", 9), nil)), pb.Status_OUT_OF_RANGE, role.ReasonLeafCount)
	// An existing leaf is still answered.
	expectLeaf(t, "existing", h.b.createLeaf(h.gen, helperReq(fmt.Sprintf("%032x", 1), nil)), pb.Status_OK, "")

	h2 := newVMMHarness(t)
	if err := os.WriteFile(filepath.Join(h2.k.scopePath(), layout.HelpersDir, layout.FileMaxDescendants), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectLeaf(t, "first", h2.b.createLeaf(h2.gen, helperReq(fmt.Sprintf("%032x", 1), nil)), pb.Status_OK, "")
	expectLeaf(t, "kernel bound", h2.b.createLeaf(h2.gen, helperReq(fmt.Sprintf("%032x", 2), nil)), pb.Status_OUT_OF_RANGE, role.ReasonLeafCount)
}

// TestLeafGeneration: every leaf verb refuses a request that names another
// scope generation, or none; a missing scope is reported missing.
func TestLeafGeneration(t *testing.T) {
	h := newVMMHarness(t)
	ctx := context.Background()
	for _, gen := range []uint64{0, h.gen + 1} {
		expectLeaf(t, "create", h.b.createLeaf(gen, helperReq(testOp, nil)), pb.Status_SCOPE_GENERATION, role.ReasonGeneration)
		expectLeaf(t, "kill", h.b.killLeaf(ctx, gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: testOp}), pb.Status_SCOPE_GENERATION, role.ReasonGeneration)
		expectLeaf(t, "kill helpers", h.b.killHelpers(ctx, gen, &pb.KillHelpers{}), pb.Status_SCOPE_GENERATION, role.ReasonGeneration)
		expectLeaf(t, "remove", h.b.removeLeaf(gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: testOp}), pb.Status_SCOPE_GENERATION, role.ReasonGeneration)
	}
	if _, err := os.Stat(filepath.Join(h.k.scopePath(), layout.HelpersDir, testOp)); err == nil {
		t.Error("a leaf was created under another generation")
	}
	h.b.o.OpenScope = func() (cgroupfs.Dir, error) { return h.k.open(filepath.Join(h.k.root, "absent.scope")) }
	expectLeaf(t, "missing scope", h.b.createLeaf(h.gen, helperReq(testOp, nil)), pb.Status_SCOPE_UNKNOWN, role.ReasonScopeMissing)
}

// TestKillLeaf: a kill empties the leaf and answers once it is
// unpopulated; an absent leaf is already dead; a leaf that does not empty
// in time is a timeout.
func TestKillLeaf(t *testing.T) {
	h := newVMMHarness(t)
	ctx := context.Background()
	expectLeaf(t, "create", h.b.createLeaf(h.gen, helperReq(testOp, nil)), pb.Status_OK, "")
	leafDir := filepath.Join(h.k.scopePath(), layout.HelpersDir, testOp)
	h.k.place(leafDir, 8001)
	h.k.place(leafDir, 8002)
	o := h.b.killLeaf(ctx, h.gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: testOp})
	expectLeaf(t, "kill", o, pb.Status_OK, "")
	if o.leaf.GetPopulated() || h.k.where(8001) != "" || h.k.kills[leafDir] != 1 {
		t.Errorf("leaf %v, kills %v", o.leaf, h.k.kills)
	}
	expectLeaf(t, "absent", h.b.killLeaf(ctx, h.gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-1"}), pb.Status_OK, "")

	h.k.place(leafDir, 8003)
	h.k.unkillable[8003] = true
	o = h.b.killLeaf(ctx, h.gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: testOp, DeadlineMs: 50})
	expectLeaf(t, "unkillable", o, pb.Status_TIMEOUT, role.ReasonDeadline)
	expectLeaf(t, "deadline over the bound", h.b.killLeaf(ctx, h.gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: testOp, DeadlineMs: 60001}),
		pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expectLeaf(t, "bad name", h.b.killLeaf(ctx, h.gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: layout.AnchorDir}),
		pb.Status_BAD_REQUEST, role.ReasonInvalid)
	if h.k.kills[filepath.Join(h.k.scopePath(), layout.AnchorDir)] != 0 {
		t.Error("the anchor was killed")
	}
}

// TestKillHelpers: one operation's leaf, or the whole helpers/ subtree.
func TestKillHelpers(t *testing.T) {
	h := newVMMHarness(t)
	ctx := context.Background()
	other := strings.Repeat("e", 32)
	for _, n := range []string{testOp, other} {
		expectLeaf(t, "create", h.b.createLeaf(h.gen, helperReq(n, nil)), pb.Status_OK, "")
	}
	h.k.place(filepath.Join(h.k.scopePath(), layout.HelpersDir, testOp), 8101)
	h.k.place(filepath.Join(h.k.scopePath(), layout.HelpersDir, other), 8102)
	op, err := hex.DecodeString(testOp)
	if err != nil {
		t.Fatal(err)
	}
	expectLeaf(t, "one operation", h.b.killHelpers(ctx, h.gen, &pb.KillHelpers{OpId: op}), pb.Status_OK, "")
	if h.k.where(8101) != "" || h.k.where(8102) == "" {
		t.Errorf("kill by operation: %q %q", h.k.where(8101), h.k.where(8102))
	}
	expectLeaf(t, "all", h.b.killHelpers(ctx, h.gen, &pb.KillHelpers{}), pb.Status_OK, "")
	if h.k.where(8102) != "" {
		t.Error("kill of all helpers left a process")
	}
	expectLeaf(t, "bad op id", h.b.killHelpers(ctx, h.gen, &pb.KillHelpers{OpId: []byte{1, 2}}), pb.Status_BAD_REQUEST, role.ReasonInvalid)
}

// TestRemoveLeaf: an empty leaf is removed, a populated one refused, an
// absent one already removed.
func TestRemoveLeaf(t *testing.T) {
	h := newVMMHarness(t)
	expectLeaf(t, "create", h.b.createLeaf(h.gen, helperReq(testOp, nil)), pb.Status_OK, "")
	leafDir := filepath.Join(h.k.scopePath(), layout.HelpersDir, testOp)
	h.k.place(leafDir, 8201)
	req := &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: testOp}
	expectLeaf(t, "populated", h.b.removeLeaf(h.gen, req), pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
	h.k.exit(8201)
	expectLeaf(t, "empty", h.b.removeLeaf(h.gen, req), pb.Status_OK, "")
	if _, err := os.Stat(leafDir); err == nil {
		t.Error("the leaf is still there")
	}
	expectLeaf(t, "absent", h.b.removeLeaf(h.gen, req), pb.Status_OK, "")
}

// procTree writes a fake /proc.
type procTree struct {
	t    *testing.T
	root string
}

func (p procTree) add(pid int, comm string, flags uint64, start uint64, uid uint32, cgroup string) {
	dir := filepath.Join(p.root, fmt.Sprint(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		p.t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (%s) S 1 %d %d 0 -1 %d 0 0 0 0 0 0 0 0 20 0 1 0 %d 1000 100 18446744073709551615\n", pid, comm, pid, pid, flags, start)
	files := map[string]string{
		"stat":   stat,
		"status": fmt.Sprintf("Name:\t%s\nUid:\t%d\t%d\t%d\t%d\nGid:\t0\t0\t0\t0\n", comm, uid, uid, uid, uid),
		"cgroup": "0::" + cgroup + "\n",
	}
	for f, c := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(c), 0o600); err != nil {
			p.t.Fatal(err)
		}
	}
}

// TestScanMatchRule: processes are reported by uid range, or as root by a
// workload name, when outside their leaf; never another uid by its name
// alone; kernel threads are skipped.
func TestScanMatchRule(t *testing.T) {
	p := procTree{t: t, root: t.TempDir()}
	scope := layout.ScopeCgroupPath
	p.add(1, "systemd", 0, 1, 0, "/init.scope")
	p.add(2, "kthreadd", pfKthread, 2, 0, "/")
	p.add(10, "cloud-hyperviso", 0, 10, 1000001, scope+"/vms/vm-1")         // VM uid in its leaf
	p.add(11, "cloud-hyperviso", 0, 11, 1000002, "/system.slice/x.service") // VM uid outside
	p.add(12, "qemu-img", 0, 12, 3000001, scope+"/helpers/"+testOp)         // slot uid in a helper leaf
	p.add(13, "qemu-img", 0, 13, 3000002, scope)                            // slot uid in the scope root
	p.add(14, "qemu-img", 0, 14, 0, "/user.slice")                          // root workload outside
	p.add(15, "qemu-img", 0, 15, 1000, "/user.slice")                       // another uid by name only
	p.add(16, "cloud-hyperviso", 0, 16, 1000003, scope+"/helpers/"+testOp)  // VM uid in a helper leaf
	p.add(17, "bash", 0, 17, 0, scope+"/vms/vm-1")                          // root, not a workload name
	p.add(18, "qemu-img", 0, 18, 0, scope+"/helpers/"+testOp)               // root workload in a leaf
	cfg := testConfig(t, nil)
	res := scanProc(p.root, cfg, time.Now().Add(time.Minute), time.Now)
	var got []int32
	for _, e := range res.GetEntries() {
		got = append(got, e.GetPid())
	}
	want := []int32{11, 13, 14, 16}
	if fmt.Sprint(got) != fmt.Sprint(want) || res.GetUnknown() || res.GetOverflow() {
		t.Errorf("reported %v (unknown %v), want %v", got, res.GetUnknown(), want)
	}
	for _, e := range res.GetEntries() {
		if e.GetPid() == 11 && (e.GetComm() != "cloud-hyperviso" || e.GetUid() != 1000002 || e.GetStartTime() != 11 || e.GetCgroup() != "/system.slice/x.service") {
			t.Errorf("entry %v", e)
		}
	}
}

// TestScanBounds: at most 256 entries with the overflow flag; past the time
// budget the answer is unknown; callers within a second share a scan.
func TestScanBounds(t *testing.T) {
	p := procTree{t: t, root: t.TempDir()}
	for i := 0; i < 300; i++ {
		p.add(100+i, "x", 0, uint64(i), 1000000+uint32(i), "/user.slice")
	}
	cfg := testConfig(t, nil)
	res := scanProc(p.root, cfg, time.Now().Add(time.Minute), time.Now)
	if len(res.GetEntries()) != maxScanEntries || !res.GetOverflow() {
		t.Errorf("%d entries, overflow %v", len(res.GetEntries()), res.GetOverflow())
	}
	if res := scanProc(p.root, cfg, time.Now().Add(-time.Second), time.Now); !res.GetUnknown() {
		t.Error("a scan past its budget is not unknown")
	}
	// A malformed entry makes the answer unknown, not silent.
	if err := os.WriteFile(filepath.Join(p.root, "100", "stat"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := scanProc(p.root, cfg, time.Now().Add(time.Minute), time.Now); !res.GetUnknown() {
		t.Error("an unreadable process left the answer known")
	}

	now := time.Unix(1000, 0)
	b := newVMMBackend(VMMOptions{Proc: p.root, Now: func() time.Time { return now }}, cfg)
	first := b.scan("")
	if b.scan("") != first {
		t.Error("a scan within a second was not shared")
	}
	now = now.Add(2 * time.Second)
	if b.scan("") == first {
		t.Error("a later scan reused the old result")
	}
}

// TestParseStat: the command name may hold spaces and parentheses.
func TestParseStat(t *testing.T) {
	var p procInfo
	line := "42 (a) b (c)) S 1 42 42 0 -1 2097152 0 0 0 0 0 0 0 0 20 0 1 0 777 0 0\n"
	if err := parseStat([]byte(line), &p); err != nil || p.comm != "a) b (c)" || !p.kernel || p.start != 777 {
		t.Errorf("parseStat = %+v, %v", p, err)
	}
	for _, bad := range []string{"", "42 x", "42 (x) S 1", "42 (x) S 1 1 1 0 -1 notanumber 0 0 0 0 0 0 0 0 20 0 1 0 7"} {
		if err := parseStat([]byte(bad), &p); err == nil {
			t.Errorf("parseStat(%q) accepted", bad)
		}
	}
}

// TestServerVMMVerbs: the vmm role serves the leaf and scan verbs through
// the socket when its backend is configured, and audits the leaf.
func TestServerVMMVerbs(t *testing.T) {
	vh := newVMMHarness(t)
	h := start(t, role.VMM, func(o *Options) {
		o.VMM = &VMMOptions{OpenScope: vh.b.o.OpenScope, Proc: t.TempDir()}
	})
	// The generic request carries no generation: refused.
	expect(t, "create without generation", h.call(t, role.VerbCreateLeaf, nil), pb.Status_BAD_REQUEST, role.ReasonInvalid)
	resp := h.call(t, role.VerbScanVMM, nil)
	expect(t, "scan", resp, pb.Status_OK, "")
	if resp.GetScan() == nil {
		t.Error("no scan result")
	}
	expect(t, "kill helpers without generation", h.call(t, role.VerbKillHelpers, nil), pb.Status_SCOPE_GENERATION, role.ReasonGeneration)
}
