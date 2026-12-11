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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsident"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/sysdbus"
)

// scopeHarness is a scope backend over the fakes.
type scopeHarness struct {
	k      *fakeCgroupTree
	m      *fakeManager
	sp     *fakeSpawner
	mounts *fakeMounts
	uids   map[int]uint32
	cfg    *config.Config
	b      *scopeBackend
	dials  int
	mu     sync.Mutex
	now    time.Time
	// exitOnMove: pid exits during its move into anchor/.
	exitOnMove map[int]bool
}

// testFSUUID is the configured identity of every test mount.
const testFSUUID = "0123abcd-4567-89ef-0011-223344556677"

// fakeRef pins a fake process.
type fakeRef struct {
	h   *scopeHarness
	pid int
}

func (r fakeRef) Alive() bool {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	exits := r.h.exitOnMove[r.pid]
	r.h.mu.Unlock()
	defer r.h.mu.Lock()
	return !exits || !strings.HasSuffix(r.h.k.where(r.pid), "/"+layout.AnchorDir)
}
func (r fakeRef) Close() error { return nil }

func newScopeHarness(t *testing.T) *scopeHarness {
	t.Helper()
	k := newFakeCgroupTree(t)
	sp := &fakeSpawner{k: k}
	h := &scopeHarness{k: k, sp: sp, m: newFakeManager(k, sp), mounts: &fakeMounts{}, uids: map[int]uint32{}, cfg: testConfig(t, nil),
		now: time.Unix(1_800_000_000, 0), exitOnMove: map[int]bool{}}
	h.cfg.VMScope.StateFSUUID = testFSUUID
	for i := range h.cfg.Pools {
		h.cfg.Pools[i].FSUUID = testFSUUID
	}
	h.b = newScopeBackend(h.options(), h.cfg, logr.Discard())
	return h
}

func (h *scopeHarness) options() ScopeOptions {
	return ScopeOptions{
		Dial: func(context.Context) (sysdbus.Manager, error) {
			h.mu.Lock()
			h.dials++
			h.mu.Unlock()
			return h.m, nil
		},
		OpenSlice: func() (cgroupfs.Dir, error) { return h.k.open(h.k.root) },
		Anchors:   h.sp,
		Mounts:    h.mounts,
		BootID:    func() ([16]byte, error) { return testBootID, nil },
		ProcUID: func(pid int) (uint32, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if u, ok := h.uids[pid]; ok {
				return u, nil
			}
			if h.sp.isAnchor(pid) {
				return h.cfg.AnchorUID, nil
			}
			return 0, errors.New("no such process")
		},
		JobTimeout:     200 * time.Millisecond,
		ReleaseTimeout: 10 * time.Millisecond,
		PidRef: func(pid int) (PidRef, error) {
			if h.k.where(pid) == "" {
				return nil, unix.ESRCH
			}
			return fakeRef{h: h, pid: pid}, nil
		},
		Now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
	}
}

// advance moves the harness clock past the creation backoff.
func (h *scopeHarness) advance() {
	h.mu.Lock()
	h.now = h.now.Add(DefaultCreateBackoff + time.Second)
	h.mu.Unlock()
}

func (h *scopeHarness) ensure(t *testing.T) outcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.b.ensure(ctx)
}

func expectOutcome(t *testing.T, what string, o outcome, s pb.Status, reason string) {
	t.Helper()
	if o.status != s || o.reason != reason {
		t.Fatalf("%s: %s/%q (%v), want %s/%q", what, o.status, o.reason, o.err, s, reason)
	}
	if !role.ValidReason(o.status, o.reason) {
		t.Errorf("%s: reason %q is outside the closed set of %s", what, o.reason, o.status)
	}
}

// propNames lists the names of a property list.
func propNames(ps []sysdbus.Property) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Name)
	}
	return out
}

func readbackOf(t *testing.T, si *pb.ScopeInfo, name string) string {
	t.Helper()
	for _, p := range si.GetProperties() {
		if p.GetName() == name {
			return p.GetValue()
		}
	}
	t.Fatalf("no readback of %s in %v", name, si.GetProperties())
	return ""
}

// TestEnsureScopeCreates: a missing scope is created with every mandatory
// property, the anchor ends in anchor/ and is told the scope is complete,
// the layout is complete with its descendant bounds, and the answer is the
// directory's inode and the boot id.
func TestEnsureScopeCreates(t *testing.T) {
	h := newScopeHarness(t)
	o := h.ensure(t)
	expectOutcome(t, "create", o, pb.Status_OK, "")
	props := propNames(h.m.scopeUnitProps())
	for _, want := range []string{propSlice, propDelegate, propDelegateControllers, propOOMPolicy, propRefuseManualStop,
		propManagedOOMPreference, propCollectMode, propAfter, propBefore, propPIDs} {
		if !slices.Contains(props, want) {
			t.Errorf("the scope was started without %s: %v", want, props)
		}
	}
	for _, p := range h.m.scopeUnitProps() {
		if p.Name == propCollectMode {
			if s, _ := p.Value.String(); s != "inactive-or-failed" {
				t.Errorf("CollectMode=%q", s)
			}
		}
		if p.Name == propAfter {
			after, _ := p.Value.Strings()
			for _, u := range []string{"remote-fs.target", "systemd-sysext.service", "srv-vrtg-default.mount"} {
				if !slices.Contains(after, u) {
					t.Errorf("After lacks %s: %v", u, after)
				}
			}
		}
		if p.Name == "RequiresMountsFor" {
			t.Error("the scope requires its mounts")
		}
	}
	live := h.sp.live()
	if len(live) != 1 || !live[0].anchored {
		t.Fatalf("anchors: %d live", len(live))
	}
	if got := h.k.where(live[0].pid); got != filepath.Join(h.k.scopePath(), layout.AnchorDir) {
		t.Errorf("the anchor is in %s", got)
	}
	for rel, want := range map[string]string{
		layout.ScopeUnit + "/" + layout.FileProcs:                                    "",
		layout.ScopeUnit + "/" + layout.FileMaxDescendants:                           "23",
		layout.ScopeUnit + "/" + layout.HelpersDir + "/" + layout.FileMaxDescendants: "20",
		layout.ScopeUnit + "/" + layout.VMsDir + "/" + layout.FileMaxDescendants:     "0",
		layout.ScopeUnit + "/" + layout.FileSubtreeControl:                           "cpu memory pids",
		layout.ScopeUnit + "/" + layout.HelpersDir + "/" + layout.FileSubtreeControl: "memory pids",
	} {
		if got := h.k.read(t, rel); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	var st unix.Stat_t
	if err := unix.Stat(h.k.scopePath(), &st); err != nil {
		t.Fatal(err)
	}
	if o.info.GetCgroupId() != st.Ino || string(o.info.GetBootId()) != string(testBootID[:]) {
		t.Errorf("info %v", o.info)
	}
	if readbackOf(t, o.info, layoutComplete) != "true" || readbackOf(t, o.info, layoutAnchor) != layoutPresent {
		t.Errorf("layout readback %v", o.info.GetProperties())
	}
	if readbackOf(t, o.info, propControlGroup) != layout.ScopeCgroupPath {
		t.Error("control group readback")
	}
	if specs := h.mounts.specs; len(specs) != 2 || specs[0].Path != "/" || specs[1].Path != "/srv/vrtg/default" {
		t.Errorf("mount precondition specs %v", specs)
	}
}

// TestEnsureScopeIdempotent: a second ENSURE_SCOPE reads the scope back and
// creates nothing.
func TestEnsureScopeIdempotent(t *testing.T) {
	h := newScopeHarness(t)
	first := h.ensure(t)
	expectOutcome(t, "first", first, pb.Status_OK, "")
	second := h.ensure(t)
	expectOutcome(t, "second", second, pb.Status_OK, "")
	if h.m.startCount() != 1 || len(h.sp.live()) != 1 {
		t.Errorf("starts %d, live anchors %d", h.m.startCount(), len(h.sp.live()))
	}
	if first.info.GetCgroupId() != second.info.GetCgroupId() {
		t.Error("the generation changed")
	}
}

// TestEnsureScopeRepairsLayout: a scope that lost its anchor (kept alive by
// a workload) and its helpers/ directory is repaired: re-anchored into
// anchor/ and completed, never created again.
func TestEnsureScopeRepairsLayout(t *testing.T) {
	h := newScopeHarness(t)
	expectOutcome(t, "create", h.ensure(t), pb.Status_OK, "")
	old := h.sp.live()[0]
	h.k.exit(old.pid)
	old.exited = true
	workload := 7777
	h.uids[workload] = 3000001
	if err := os.Mkdir(filepath.Join(h.k.scopePath(), layout.VMsDir, "vm-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.k.initDir(filepath.Join(h.k.scopePath(), layout.VMsDir, "vm-1"))
	h.k.place(filepath.Join(h.k.scopePath(), layout.VMsDir, "vm-1"), workload)
	helpers := filepath.Join(h.k.scopePath(), layout.HelpersDir)
	for _, f := range []string{layout.FileProcs, layout.FileEvents, layout.FileKill, layout.FileSubtreeControl,
		layout.FileControllers, layout.FileMaxDescendants, layout.FileMemoryMax, layout.FilePidsMax, layout.FileCPUWeight,
		layout.FileCPUMax, layout.FileMemorySwapMax} {
		_ = os.Remove(filepath.Join(helpers, f))
	}
	if err := os.Remove(helpers); err != nil {
		t.Fatal(err)
	}

	st := h.b.status(context.Background())
	expectOutcome(t, "status before the repair", st, pb.Status_OK, "")
	if readbackOf(t, st.info, layoutAnchor) != layoutAbsent || readbackOf(t, st.info, layoutComplete) != "false" {
		t.Errorf("status readback %v", st.info.GetProperties())
	}
	if _, err := os.Stat(helpers); err == nil {
		t.Error("SCOPE_STATUS repaired the layout")
	}

	o := h.ensure(t)
	expectOutcome(t, "repair", o, pb.Status_OK, "")
	if h.m.startCount() != 1 {
		t.Errorf("the scope was started %d times", h.m.startCount())
	}
	if _, err := os.Stat(helpers); err != nil {
		t.Errorf("helpers/ not repaired: %v", err)
	}
	live := h.sp.live()
	if len(live) != 1 || !live[0].anchored || h.k.where(live[0].pid) != filepath.Join(h.k.scopePath(), layout.AnchorDir) {
		t.Fatalf("not re-anchored: %d live", len(live))
	}
	if readbackOf(t, o.info, layoutComplete) != "true" {
		t.Error("the repaired layout is reported incomplete")
	}
}

// TestEnsureScopeRepairsModes: a scope whose helpers/ and vms/ were made
// 0700 (under the helpers' umask, before the mode was set explicitly) reads
// as incomplete, and ENSURE_SCOPE sets them to 0755 without starting a new
// scope, so the agent can read its leaves' cgroup.events again.
func TestEnsureScopeRepairsModes(t *testing.T) {
	h := newScopeHarness(t)
	expectOutcome(t, "create", h.ensure(t), pb.Status_OK, "")
	dirs := []string{filepath.Join(h.k.scopePath(), layout.HelpersDir), filepath.Join(h.k.scopePath(), layout.VMsDir)}
	for _, d := range dirs {
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st := h.b.status(context.Background())
	expectOutcome(t, "status before the repair", st, pb.Status_OK, "")
	if readbackOf(t, st.info, layoutComplete) != "false" {
		t.Error("a scope with 0700 leaves' parents reads complete")
	}
	o := h.ensure(t)
	expectOutcome(t, "repair", o, pb.Status_OK, "")
	if h.m.startCount() != 1 {
		t.Errorf("the scope was started %d times", h.m.startCount())
	}
	for _, d := range dirs {
		fi, err := os.Stat(d)
		if err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("%s after the repair: %v, %v", filepath.Base(d), fi.Mode().Perm(), err)
		}
	}
	if readbackOf(t, o.info, layoutComplete) != "true" {
		t.Error("the repaired layout is reported incomplete")
	}
}

// TestEnsureScopeRootProcesses: an anchor-uid process left in the scope
// root (a crash between the start and the move) is moved into anchor/; a
// process of any other uid there is a conflict, and nothing is moved.
func TestEnsureScopeRootProcesses(t *testing.T) {
	h := newScopeHarness(t)
	expectOutcome(t, "create", h.ensure(t), pb.Status_OK, "")
	stray := 6001
	h.uids[stray] = h.cfg.AnchorUID
	h.k.place(h.k.scopePath(), stray)
	expectOutcome(t, "anchor-uid process", h.ensure(t), pb.Status_OK, "")
	if h.k.where(stray) != filepath.Join(h.k.scopePath(), layout.AnchorDir) {
		t.Errorf("the anchor-uid process is in %s", h.k.where(stray))
	}
	foreign := 6002
	h.uids[foreign] = 0
	h.k.place(h.k.scopePath(), foreign)
	expectOutcome(t, "foreign process", h.ensure(t), pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict)
	if h.k.where(foreign) != h.k.scopePath() {
		t.Error("the foreign process was moved")
	}
	expectOutcome(t, "status with a foreign process", h.b.status(context.Background()), pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict)
}

// TestEnsureScopeFailedJobLeaksNoProcess: when the scope's job fails, the
// anchor's lifeline is closed, the anchor exits, and nothing is killed.
func TestEnsureScopeFailedJobLeaksNoProcess(t *testing.T) {
	h := newScopeHarness(t)
	h.m.jobResult = "failed"
	expectOutcome(t, "failed job", h.ensure(t), pb.Status_INTERNAL, role.ReasonScopeCreateFailed)
	if live := h.sp.live(); len(live) != 0 {
		t.Errorf("%d anchors left running", len(live))
	}
	if len(h.k.kills) != 0 {
		t.Errorf("cgroup.kill written: %v", h.k.kills)
	}
	for _, hd := range h.sp.handles {
		if hd.anchored || !hd.released {
			t.Errorf("anchor %d anchored %v released %v", hd.pid, hd.anchored, hd.released)
		}
	}
}

// TestEnsureScopeJobTimeout: a job that never completes is a timeout and
// leaves no anchor.
func TestEnsureScopeJobTimeout(t *testing.T) {
	h := newScopeHarness(t)
	h.m.jobResult = ""
	expectOutcome(t, "job timeout", h.ensure(t), pb.Status_TIMEOUT, role.ReasonDeadline)
	if live := h.sp.live(); len(live) != 0 {
		t.Errorf("%d anchors left running", len(live))
	}
}

// TestEnsureScopeStuckAnchor: an anchor that does not exit after its
// lifeline closes is killed through the scope root only when the scope root
// holds exactly it.
func TestEnsureScopeStuckAnchor(t *testing.T) {
	h := newScopeHarness(t)
	h.sp.stuck = true
	h.m.override[propOOMPolicy] = sysdbus.StringValue("stop")
	expectOutcome(t, "readback mismatch", h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty)
	if h.k.kills[h.k.scopePath()] != 1 {
		t.Fatalf("scope root kills: %v", h.k.kills)
	}
	// The scope's anchor (the last started; the probes' come first) was
	// killed.
	last := h.sp.handles[len(h.sp.handles)-1]
	if !slices.Contains(h.k.killed, last.pid) {
		t.Errorf("the stuck anchor %d was not killed: %v", last.pid, h.k.killed)
	}

	// Another process in the scope root: no kill.
	h2 := newScopeHarness(t)
	h2.sp.stuck = true
	h2.m.override[propOOMPolicy] = sysdbus.StringValue("stop")
	other := 6100
	h2.uids[other] = 0
	jm := &joiningManager{fakeManager: h2.m, k: h2.k, pid: other}
	h2.b.o.Dial = func(context.Context) (sysdbus.Manager, error) { return jm, nil }
	expectOutcome(t, "mismatch with another process", h2.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty)
	if h2.k.kills[h2.k.scopePath()] != 0 {
		t.Errorf("the scope root holding another process was killed: %v", h2.k.kills)
	}
}

// joiningManager places one more process in the scope root after the start.
type joiningManager struct {
	*fakeManager
	k   *fakeCgroupTree
	pid int
}

func (j *joiningManager) StartTransientUnit(ctx context.Context, name, mode string, props []sysdbus.Property) (string, error) {
	job, err := j.fakeManager.StartTransientUnit(ctx, name, mode, props)
	if err == nil && name == layout.ScopeUnit {
		j.k.place(j.k.scopePath(), j.pid)
	}
	return job, err
}

// TestEnsureScopeMountPrecondition: the scope is created only while the
// state mount and every pool are mounted; without a configured state mount
// it is never created.
func TestEnsureScopeMountPrecondition(t *testing.T) {
	h := newScopeHarness(t)
	h.mounts.err = errNotMounted
	expectOutcome(t, "unmounted pool", h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonMount)
	if h.m.startCount() != 0 || len(h.sp.handles) != 0 {
		t.Errorf("starts %d, anchors %d", h.m.startCount(), len(h.sp.handles))
	}
	h2 := newScopeHarness(t)
	h2.cfg.VMScope.StateMount = ""
	expectOutcome(t, "no state mount", h2.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonMount)
	if h2.m.startCount() != 0 {
		t.Error("a scope was created without a state mount")
	}
}

// TestEnsureScopeReadbackRules: set properties are compared as supersets
// (systemd adds implicit members), scalar ones for equality; a mismatch
// releases the anchor.
func TestEnsureScopeReadbackRules(t *testing.T) {
	h := newScopeHarness(t)
	expectOutcome(t, "implicit After members", h.ensure(t), pb.Status_OK, "")

	for name, over := range map[string]map[string]sysdbus.Value{
		"fewer controllers": {propDelegateControllers: sysdbus.StringsValue([]string{"cpu", "memory"})},
		"OOMPolicy":         {propOOMPolicy: sysdbus.StringValue("stop")},
		"Delegate":          {propDelegate: sysdbus.BoolValue(false)},
		"control group":     {propControlGroup: sysdbus.StringValue("/system.slice/vrtg-vms.scope")},
		"wrong type":        {propSlice: sysdbus.BoolValue(true)},
	} {
		h := newScopeHarness(t)
		h.m.override = over
		expectOutcome(t, name, h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty)
		if live := h.sp.live(); len(live) != 0 {
			t.Errorf("%s: %d anchors left", name, len(live))
		}
	}
	for name, over := range map[string]map[string]sysdbus.Value{
		"CollectMode":      {propCollectMode: sysdbus.StringValue("inactive")},
		"RefuseManualStop": {propRefuseManualStop: sysdbus.BoolValue(false)},
		"Before":           {propBefore: sysdbus.StringsValue([]string{"other.service"})},
	} {
		h := newScopeHarness(t)
		h.m.unitOverride = over
		expectOutcome(t, name, h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty)
	}
	// An existing scope that does not read back is a conflict.
	h3 := newScopeHarness(t)
	expectOutcome(t, "create", h3.ensure(t), pb.Status_OK, "")
	h3.m.override = map[string]sysdbus.Value{propOOMPolicy: sysdbus.StringValue("stop")}
	expectOutcome(t, "existing scope", h3.ensure(t), pb.Status_SCOPE_CONFLICT, role.ReasonScopeProperty)
}

// TestEnsureScopeMandatoryRefused: systemd refusing a mandatory property is
// an unsupported host.
func TestEnsureScopeMandatoryRefused(t *testing.T) {
	h := newScopeHarness(t)
	h.m.reject[propOOMPolicy] = sysdbus.ErrInvalidArgs
	expectOutcome(t, "OOMPolicy refused", h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty)
	if live := h.sp.live(); len(live) != 0 {
		t.Errorf("%d anchors left", len(live))
	}
}

// TestEnsureScopeProbes: optional properties are probed in throwaway
// scopes and decided by the D-Bus error name; the anchor goes by pidfd
// when systemd takes one, else by pid.
func TestEnsureScopeProbes(t *testing.T) {
	h := newScopeHarness(t)
	h.sp.pidfds = true
	h.m.reject[propWantsMountsFor] = sysdbus.ErrPropertyReadOnly
	o := h.ensure(t)
	expectOutcome(t, "probed", o, pb.Status_OK, "")
	names := propNames(h.m.scopeUnitProps())
	if slices.Contains(names, propWantsMountsFor) || !slices.Contains(names, propTimeoutStopUSec) {
		t.Errorf("optional properties %v", names)
	}
	if !slices.Contains(names, propPIDFDs) || slices.Contains(names, propPIDs) {
		t.Errorf("the anchor was not handed by pidfd: %v", names)
	}
	if !slices.Equal(o.info.GetDropped(), []string{propWantsMountsFor}) {
		t.Errorf("dropped %v", o.info.GetDropped())
	}
	if len(h.m.probes) != 3 {
		t.Errorf("probes %v", h.m.probes)
	}
	for _, hd := range h.sp.handles[:3] {
		if !hd.released || hd.anchored {
			t.Errorf("probe anchor %d not released", hd.pid)
		}
	}
	// Probed once per helper process.
	expectOutcome(t, "again", h.ensure(t), pb.Status_OK, "")
	if len(h.m.probes) != 3 {
		t.Errorf("probed again: %v", h.m.probes)
	}

	// pidfds refused by name: the anchor goes by pid.
	h2 := newScopeHarness(t)
	h2.sp.pidfds = true
	h2.m.reject[propPIDFDs] = sysdbus.ErrPropertyReadOnly
	expectOutcome(t, "no pidfds", h2.ensure(t), pb.Status_OK, "")
	names = propNames(h2.m.scopeUnitProps())
	if !slices.Contains(names, propPIDs) || slices.Contains(names, propPIDFDs) {
		t.Errorf("anchor property %v", names)
	}
}

// TestEnsureScopeProbeUndecided: a probe error that is not a refusal by
// name leaves the property undecided: the creation fails, nothing is
// cached, and the next call probes again.
func TestEnsureScopeProbeUndecided(t *testing.T) {
	h := newScopeHarness(t)
	h.m.reject[propTimeoutStopUSec] = "org.freedesktop.DBus.Error.AccessDenied"
	expectOutcome(t, "undecided", h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe)
	if h.m.startCount() != 0 {
		t.Error("the scope was created with an undecided property")
	}
	delete(h.m.reject, propTimeoutStopUSec)
	n := len(h.m.probes)
	// Within the backoff the failure is answered again, without a retry.
	expectOutcome(t, "within the backoff", h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe)
	if len(h.m.probes) != n {
		t.Error("retried within the creation backoff")
	}
	h.advance()
	expectOutcome(t, "decided", h.ensure(t), pb.Status_OK, "")
	if len(h.m.probes) == n {
		t.Error("the undecided result was cached")
	}
	if live := h.sp.live(); len(live) != 1 {
		t.Errorf("%d anchors live", len(live))
	}
}

// TestEnsureScopeLosesRace: when another creator wins (the unit exists),
// the scope is read again and verified, not created twice.
func TestEnsureScopeLosesRace(t *testing.T) {
	h := newScopeHarness(t)
	raced := false
	h.m.beforeStart = func() error {
		if raced {
			return nil
		}
		raced = true
		// The other creator: a complete scope with its own anchor.
		h.m.beforeStart = nil
		winner := &fakeHandle{s: h.sp, pid: 4242, pidfd: -1}
		h.sp.mu.Lock()
		h.sp.handles = append(h.sp.handles, winner)
		h.sp.mu.Unlock()
		if _, err := h.m.StartTransientUnit(context.Background(), layout.ScopeUnit, "fail", append(
			mandatoryScopeProperties(h), sysdbus.Property{Name: propPIDs, Value: sysdbus.PIDsValue([]uint32{4242})})); err != nil {
			return err
		}
		winner.anchored = true
		return &sysdbus.Error{Name: sysdbus.ErrUnitExists}
	}
	o := h.ensure(t)
	expectOutcome(t, "lost the race", o, pb.Status_OK, "")
	if h.m.startCount() != 1 {
		t.Errorf("starts %d", h.m.startCount())
	}
	if h.k.where(4242) != filepath.Join(h.k.scopePath(), layout.AnchorDir) {
		t.Errorf("the winner's anchor is in %s", h.k.where(4242))
	}
	if live := h.sp.live(); len(live) != 1 {
		t.Errorf("%d anchors live (the loser's must have exited)", len(live))
	}
}

// mandatoryScopeProperties are the mandatory properties as sent.
func mandatoryScopeProperties(h *scopeHarness) []sysdbus.Property {
	_, units := scopeMounts(h.cfg)
	var out []sysdbus.Property
	for _, p := range mandatoryProps(units) {
		out = append(out, sysdbus.Property{Name: p.name, Value: p.value})
	}
	return out
}

// TestScopeStatus: SCOPE_STATUS reports a missing scope as missing, a
// directory without a unit as a conflict, an unreadable systemd as
// unreadable, and never changes anything.
func TestScopeStatus(t *testing.T) {
	h := newScopeHarness(t)
	expectOutcome(t, "missing", h.b.status(context.Background()), pb.Status_SCOPE_UNKNOWN, role.ReasonScopeMissing)
	if len(h.sp.handles) != 0 || h.m.startCount() != 0 {
		t.Error("SCOPE_STATUS created something")
	}
	if err := os.Mkdir(h.k.scopePath(), 0o755); err != nil {
		t.Fatal(err)
	}
	expectOutcome(t, "directory without unit", h.b.status(context.Background()), pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict)
	expectOutcome(t, "ensure on a conflict", h.ensure(t), pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict)
	if h.m.startCount() != 0 {
		t.Error("a scope was created over a conflict")
	}
	h.m.getUnitErr = errors.New("connection reset")
	expectOutcome(t, "unreadable", h.b.status(context.Background()), pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable)
	expectOutcome(t, "ensure unreadable", h.ensure(t), pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable)
}

// TestEnsureScopeSerialised: concurrent ENSURE_SCOPE requests create one
// scope.
func TestEnsureScopeSerialised(t *testing.T) {
	h := newScopeHarness(t)
	var wg sync.WaitGroup
	results := make([]outcome, 8)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			results[i] = h.b.ensure(ctx)
		}()
	}
	wg.Wait()
	for i, r := range results {
		if r.status != pb.Status_OK {
			t.Errorf("request %d: %s %v", i, r.status, r.err)
		}
	}
	if h.m.startCount() != 1 || len(h.sp.live()) != 1 {
		t.Errorf("starts %d, live anchors %d", h.m.startCount(), len(h.sp.live()))
	}
}

// TestServerScopeVerbs: the scope role serves ENSURE_SCOPE and
// SCOPE_STATUS through the socket when its backend is configured.
func TestServerScopeVerbs(t *testing.T) {
	sh := newScopeHarness(t)
	h := start(t, role.Scope, func(o *Options) {
		opts := sh.options()
		o.Scope = &opts
		o.Config = sh.cfg
	})
	expect(t, "status before", h.call(t, role.VerbScopeStatus, nil), pb.Status_SCOPE_UNKNOWN, role.ReasonScopeMissing)
	resp := h.call(t, role.VerbEnsureScope, nil)
	expect(t, "ensure", resp, pb.Status_OK, "")
	if resp.GetScope().GetCgroupId() == 0 || len(resp.GetScope().GetProperties()) == 0 {
		t.Errorf("scope info %v", resp.GetScope())
	}
	expect(t, "status after", h.call(t, role.VerbScopeStatus, nil), pb.Status_OK, "")
	recs := h.logs.records(msgRequest)
	found := false
	for _, r := range recs {
		if r["verb"] == "ENSURE_SCOPE" && r["target"] == layout.ScopeUnit {
			found = true
		}
	}
	if !found {
		t.Error("ENSURE_SCOPE was not audited with its target")
	}
}

// TestMountInfoChecker: the mount precondition reads the mount table: the
// topmost mount at the path, a mount of a whole file system, not an
// automount point; the path opened once, that descriptor on the mount's
// device, and the UUID proved on that same descriptor.
func TestMountInfoChecker(t *testing.T) {
	dir := t.TempDir()
	mi := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(mi, []byte(strings.Join([]string{
		"22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw",
		"30 22 8:16 / /srv/vrtg/default rw shared:5 - xfs /dev/sdb rw",
		"31 22 0:40 / /srv/auto rw - autofs systemd-1 rw",
		"32 22 8:32 / /srv/with\\040space rw - xfs /dev/sdc rw",
		"33 30 8:48 / /srv/vrtg/default rw shared:6 - xfs /dev/sdd rw",
		"34 22 8:1 /var/lib/pool /srv/bound rw - ext4 /dev/sda1 rw",
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Each path opens to its own descriptor; each descriptor has a device
	// and an identity.
	fds := map[string]int{"/": 10, "/srv/vrtg/default": 11, "/srv/auto": 12, "/srv/with space": 13, "/srv/notmounted": 14, "/srv/bound": 15}
	devs := map[int]uint64{10: unix.Mkdev(8, 1), 11: unix.Mkdev(8, 48), 12: unix.Mkdev(0, 40), 13: unix.Mkdev(8, 32), 14: unix.Mkdev(8, 1), 15: unix.Mkdev(8, 1)}
	ids := map[string]string{"10 ext4": "11111111-2222-3333-4444-555555555555", "11 xfs": "0123abcd-0000-0000-0000-000000000001",
		"15 ext4": "11111111-2222-3333-4444-555555555555"}
	// The mount ids of the path descriptors (statx), and which readable
	// descriptor each one reopens to (fd+100, the same inode).
	mounts := map[int]uint64{10: 22, 11: 33, 12: 31, 13: 32, 14: 22, 15: 34}
	notRoot := map[int]bool{14: true}
	var open, closed []int
	lastRead := -1
	c := MountInfoChecker{MountInfo: mi,
		Open: func(p string) (int, error) {
			fd, ok := fds[p]
			if !ok {
				return -1, unix.ENOENT
			}
			open = append(open, fd)
			return fd, nil
		},
		Fstat: func(fd int, st *unix.Stat_t) error {
			if fd >= 100 {
				fd -= 100
			}
			st.Dev, st.Ino = devs[fd], uint64(fd)
			return nil
		},
		Statx: func(fd int) (bool, uint64, error) { return !notRoot[fd], mounts[fd], nil },
		Reopen: func(fd int) (int, error) {
			if len(open) == 0 || open[len(open)-1] != fd {
				t.Errorf("descriptor %d reopened, not the one just checked", fd)
			}
			open = append(open, fd+100)
			lastRead = fd + 100
			return fd + 100, nil
		},
		Identity: func(fd int, fsType, want string) error {
			if fd != lastRead {
				t.Errorf("the identity was read from descriptor %d, not the reopened %d", fd, lastRead)
			}
			got, ok := ids[fmt.Sprintf("%d %s", fd-100, fsType)]
			if !ok {
				return fsident.ErrUnsupported
			}
			if got != want {
				return fsident.ErrMismatch
			}
			return nil
		},
		PathIdentity: func(int, string, string) error {
			t.Error("the path descriptor proved an identity while a readable one was available")
			return fsident.ErrUnsupported
		},
		Close: func(fd int) error { closed = append(closed, fd); return nil },
	}
	good := [][]MountSpec{
		{{Path: "/"}},
		{{Path: "/", FSUUID: "11111111-2222-3333-4444-555555555555"}},
		{{Path: "/srv/vrtg/default", FSUUID: "0123abcd-0000-0000-0000-000000000001"}},
		{{Path: "/srv/with space"}},
		nil,
	}
	for _, s := range good {
		if err := c.Check(s); err != nil {
			t.Errorf("%v: %v", s, err)
		}
	}
	bad := [][]MountSpec{
		{{Path: "/srv/notmounted"}},
		{{Path: "/srv/auto"}},
		{{Path: "/", FSUUID: "99999999-2222-3333-4444-555555555555"}},
		{{Path: "/srv/with space", FSUUID: "0123abcd-0000-0000-0000-000000000001"}},
		{{Path: "/"}, {Path: "/srv/notmounted"}},
		// A bind mount of a subdirectory of the right file system.
		{{Path: "/srv/bound", FSUUID: "11111111-2222-3333-4444-555555555555"}},
	}
	for _, s := range bad {
		if err := c.Check(s); !errors.Is(err, errNotMounted) {
			t.Errorf("%v accepted: %v", s, err)
		}
	}
	// The descriptor checked is on another device than the topmost mount
	// (remounted between the table read and the open).
	devs[11] = unix.Mkdev(8, 16)
	if err := c.Check([]MountSpec{{Path: "/srv/vrtg/default", FSUUID: "0123abcd-0000-0000-0000-000000000001"}}); !errors.Is(err, errNotMounted) {
		t.Errorf("a shadowed mount accepted: %v", err)
	}
	if len(open) != len(closed) {
		t.Errorf("%d descriptors opened, %d closed", len(open), len(closed))
	}
}

// TestMountInfoCheckerUnreadableRoot: a registered pool's mount root is the
// agent's, mode 0711, which the scope role may search but not read. The
// check pins the path descriptor (the root of the table's mount), and when
// the readable reopen is refused (EACCES) proves the UUID through the path
// descriptor alone: an ext4 pool passes (so the scope is created again after
// the pool was registered), a file system no path route can identify is
// refused. A path descriptor that is not its mount's root, or a readable
// descriptor of another inode, is refused.
func TestMountInfoCheckerUnreadableRoot(t *testing.T) {
	dir := t.TempDir()
	mi := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(mi, []byte(strings.Join([]string{
		"22 1 8:1 / / rw - ext4 /dev/sda1 rw",
		"40 22 8:16 / /srv/vrtg/ext rw - ext4 /dev/sdb rw",
		"41 22 8:32 / /srv/vrtg/xfs rw - xfs /dev/sdc rw",
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const extUUID, xfsUUID = "0123abcd-0000-0000-0000-0000000000e4", "0123abcd-0000-0000-0000-0000000000f5"
	fds := map[string]int{"/srv/vrtg/ext": 11, "/srv/vrtg/xfs": 12}
	devs := map[int]uint64{11: unix.Mkdev(8, 16), 12: unix.Mkdev(8, 32)}
	mounts := map[int]uint64{11: 40, 12: 41}
	root, readable, otherInode := true, true, false
	var pathProved []int
	c := MountInfoChecker{MountInfo: mi,
		Open: func(p string) (int, error) { return fds[p], nil },
		Fstat: func(fd int, st *unix.Stat_t) error {
			ino := uint64(fd % 100)
			if fd >= 100 && otherInode {
				ino++
			}
			st.Dev, st.Ino = devs[fd%100], ino
			return nil
		},
		Statx: func(fd int) (bool, uint64, error) { return root, mounts[fd], nil },
		Reopen: func(fd int) (int, error) {
			if !readable {
				return -1, unix.EACCES
			}
			return fd + 100, nil
		},
		Identity: func(fd int, fsType, want string) error {
			if (fsType == "ext4" && want == extUUID) || (fsType == "xfs" && want == xfsUUID) {
				return nil
			}
			return fsident.ErrMismatch
		},
		PathIdentity: func(fd int, fsType, want string) error {
			pathProved = append(pathProved, fd)
			if fsType == "ext4" && want == extUUID {
				return nil
			}
			return fsident.ErrUnsupported
		},
		Close: func(int) error { return nil },
	}
	ext := []MountSpec{{Path: "/srv/vrtg/ext", FSUUID: extUUID}}
	xfs := []MountSpec{{Path: "/srv/vrtg/xfs", FSUUID: xfsUUID}}

	// Before the pool is registered its root is readable: the whole chain.
	if err := c.Check(append(ext, xfs...)); err != nil || len(pathProved) != 0 {
		t.Fatalf("readable roots: %v (path proofs %v)", err, pathProved)
	}
	// Registered: the roots are the agent's, mode 0711.
	readable = false
	if err := c.Check(ext); err != nil {
		t.Errorf("an unreadable ext4 pool root: %v", err)
	}
	if len(pathProved) != 1 || pathProved[0] != 11 {
		t.Errorf("the identity was not proved through the path descriptor: %v", pathProved)
	}
	if err := c.Check(xfs); !errors.Is(err, errNotMounted) || !errors.Is(err, fsident.ErrUnsupported) {
		t.Errorf("an unreadable xfs pool root is not refused as unprovable: %v", err)
	}
	if err := c.Check([]MountSpec{{Path: "/srv/vrtg/ext", FSUUID: xfsUUID}}); !errors.Is(err, errNotMounted) {
		t.Errorf("another UUID accepted: %v", err)
	}
	// Not the root of the table's mount (a directory below one, or another
	// mount).
	root = false
	if err := c.Check(ext); !errors.Is(err, errNotMounted) {
		t.Errorf("a path descriptor that is not a mount root accepted: %v", err)
	}
	root = true
	mounts[11] = 99
	if err := c.Check(ext); !errors.Is(err, errNotMounted) {
		t.Errorf("a path descriptor of another mount accepted: %v", err)
	}
	mounts[11] = 40
	// The readable descriptor must be the checked inode.
	readable, otherInode = true, true
	if err := c.Check(ext); !errors.Is(err, errNotMounted) {
		t.Errorf("a readable descriptor of another inode accepted: %v", err)
	}
}

// TestMountInfoCheckerKernel: on the real kernel, a path descriptor needs
// search permission only, the reopen for reading of a directory the caller
// may not read is EACCES, and statx reports "/" as a mount root and a
// directory below it as none.
func TestMountInfoCheckerKernel(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	dir := filepath.Join(t.TempDir(), "pool")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatalf("a path descriptor of a search-only directory: %v", err)
	}
	defer func() { _ = unix.Close(fd) }()
	if rfd, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0); err == nil {
		_ = unix.Close(rfd)
		t.Error("a search-only directory reopened for reading")
	} else if !errors.Is(err, unix.EACCES) {
		t.Errorf("reopen: %v, want EACCES", err)
	}
	if r, _, err := statxMount(fd); err != nil || r {
		t.Errorf("statx of a directory below a mount: root %v, %v", r, err)
	}
	slash, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(slash) }()
	if r, id, err := statxMount(slash); err != nil || !r || id == 0 {
		t.Errorf("statx of /: root %v, mount %d, %v", r, id, err)
	}
}

// TestParseBootID and the status reader.
func TestParseBootIDAndStatus(t *testing.T) {
	b, err := parseBootID("b0070102-0304-0506-0708-090a0b0c0d0e\n")
	if err != nil || b != testBootID {
		t.Errorf("parseBootID = %x, %v", b, err)
	}
	if _, err := parseBootID("nope"); err == nil {
		t.Error("a malformed boot id accepted")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "42"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "42", "status"), []byte("Name:\tx\nUid:\t566\t566\t566\t566\nGid:\t566\t566\t566\t566\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if u, err := procUIDAt(dir, 42); err != nil || u != 566 {
		t.Errorf("procUIDAt = %d, %v", u, err)
	}
	if _, err := procUIDAt(dir, 43); err == nil {
		t.Error("a missing process has a uid")
	}
}
