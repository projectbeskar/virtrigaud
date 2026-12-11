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
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/anchor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/sysdbus"
)

// This file holds the unprivileged stand-ins of the host for the scope and
// vmm verbs: a cgroup tree in a temporary directory with the kernel's
// semantics the helpers rely on, systemd's manager, and the anchor
// spawner.

func fakeCgroup2(_ int, st *unix.Statfs_t) error {
	st.Type = unix.CGROUP2_SUPER_MAGIC
	return nil
}

// fakeCgroupTree is a cgroup tree rooted at the slice directory.
type fakeCgroupTree struct {
	t    *testing.T
	mu   sync.Mutex
	root string
	// unkillable pids survive cgroup.kill.
	unkillable map[int]bool
	// killed lists the pids cgroup.kill ended.
	killed []int
	// kills counts cgroup.kill writes per directory.
	kills map[string]int
	// onKill, when set, runs for every pid a cgroup.kill ended (under the
	// tree's lock: it must not take it).
	onKill func(pid int)
	// onPlace, when set, runs for every pid a cgroup.procs write moved
	// (under the tree's lock: it must not take it).
	onPlace func(dir string, pid int)
	// procsWriteErr, when set, fails every cgroup.procs write.
	procsWriteErr error
}

func newFakeCgroupTree(t *testing.T) *fakeCgroupTree {
	t.Helper()
	k := &fakeCgroupTree{t: t, root: t.TempDir(), unkillable: map[int]bool{}, kills: map[string]int{}}
	k.initDir(k.root)
	return k
}

// initDir writes a fresh cgroup's control files.
func (k *fakeCgroupTree) initDir(dir string) {
	for f, v := range map[string]string{
		layout.FileProcs: "", layout.FileEvents: "populated 0\nfrozen 0\n", layout.FileKill: "",
		layout.FileSubtreeControl: "", layout.FileControllers: "cpu io memory pids", layout.FileMaxDescendants: "max",
		layout.FileMemoryMax: "max", layout.FilePidsMax: "max", layout.FileCPUWeight: "100",
		layout.FileCPUMax: "max 100000", layout.FileMemorySwapMax: "max",
	} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(v), 0o600); err != nil {
			k.t.Fatal(err)
		}
	}
}

func (k *fakeCgroupTree) scopePath() string { return filepath.Join(k.root, layout.ScopeUnit) }

// open opens a directory of the tree.
func (k *fakeCgroupTree) open(path string) (cgroupfs.Dir, error) {
	d, err := cgroupfs.Open(path, cgroupfs.Options{Statfs: fakeCgroup2})
	if err != nil {
		return nil, err
	}
	return &fakeDir{k: k, path: path, inner: d}, nil
}

// dirs lists every cgroup directory of the tree.
func (k *fakeCgroupTree) dirs() []string {
	var out []string
	_ = filepath.WalkDir(k.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func (k *fakeCgroupTree) readProcs(dir string) []int {
	b, _ := os.ReadFile(filepath.Join(dir, layout.FileProcs))
	p, _ := cgroupfs.ParseProcs(b)
	return p
}

func (k *fakeCgroupTree) writeProcs(dir string, pids []int) {
	var b strings.Builder
	for _, p := range pids {
		fmt.Fprintf(&b, "%d\n", p)
	}
	if err := writeAtomic(filepath.Join(dir, layout.FileProcs), b.String()); err != nil {
		k.t.Error(err)
	}
}

// recompute rewrites every cgroup.events from the processes below it.
func (k *fakeCgroupTree) recompute() {
	for _, d := range k.dirs() {
		pop := 0
		for _, e := range k.dirs() {
			if (e == d || strings.HasPrefix(e, d+"/")) && len(k.readProcs(e)) > 0 {
				pop = 1
			}
		}
		_ = writeAtomic(filepath.Join(d, layout.FileEvents), fmt.Sprintf("populated %d\nfrozen 0\n", pop))
	}
}

// writeAtomic replaces a file as the kernel's control files read: a reader
// never sees it half-written.
func writeAtomic(path, data string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// place moves pid into dir (out of any other directory).
func (k *fakeCgroupTree) place(dir string, pid int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.placeLocked(dir, pid)
}

func (k *fakeCgroupTree) placeLocked(dir string, pid int) {
	for _, d := range k.dirs() {
		k.writeProcs(d, slices.DeleteFunc(k.readProcs(d), func(p int) bool { return p == pid }))
	}
	if dir != "" {
		k.writeProcs(dir, append(k.readProcs(dir), pid))
	}
	k.recompute()
}

// exit removes pid from the tree (the process ended).
func (k *fakeCgroupTree) exit(pid int) { k.place("", pid) }

// where returns the directory holding pid, or "".
func (k *fakeCgroupTree) where(pid int) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, d := range k.dirs() {
		if slices.Contains(k.readProcs(d), pid) {
			return d
		}
	}
	return ""
}

func (k *fakeCgroupTree) read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(k.root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// fakeDir is a cgroup directory of the fake tree.
type fakeDir struct {
	k     *fakeCgroupTree
	path  string
	inner cgroupfs.Dir
}

func (d *fakeDir) Fd() int                          { return d.inner.Fd() }
func (d *fakeDir) Ino() (uint64, error)             { return d.inner.Ino() }
func (d *fakeDir) Read(file string) ([]byte, error) { return d.inner.Read(file) }
func (d *fakeDir) Children() ([]string, error)      { return d.inner.Children() }
func (d *fakeDir) Close() error                     { return d.inner.Close() }
func (d *fakeDir) RepairMode(name string, repair bool) (bool, error) {
	return d.inner.RepairMode(name, repair)
}

func (d *fakeDir) Open(name string) (cgroupfs.Dir, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &fakeDir{k: d.k, path: filepath.Join(d.path, name), inner: c}, nil
}

// descendants counts the cgroup directories below dir.
func (k *fakeCgroupTree) descendants(dir string) int {
	n := 0
	for _, e := range k.dirs() {
		if strings.HasPrefix(e, dir+"/") {
			n++
		}
	}
	return n
}

func (d *fakeDir) Mkdir(name string) error {
	d.k.mu.Lock()
	defer d.k.mu.Unlock()
	for a := d.path; strings.HasPrefix(a, d.k.root); a = filepath.Dir(a) {
		b, _ := os.ReadFile(filepath.Join(a, layout.FileMaxDescendants))
		if max, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && d.k.descendants(a)+1 > max {
			return fmt.Errorf("mkdir %s: %w", name, unix.EAGAIN)
		}
		if a == d.k.root {
			break
		}
	}
	if err := d.inner.Mkdir(name); err != nil {
		return err
	}
	d.k.initDir(filepath.Join(d.path, name))
	return nil
}

func (d *fakeDir) Rmdir(name string) error {
	d.k.mu.Lock()
	defer d.k.mu.Unlock()
	child := filepath.Join(d.path, name)
	if _, err := os.Stat(child); err != nil {
		return fmt.Errorf("rmdir: %w", err)
	}
	for _, e := range d.k.dirs() {
		if e == child || strings.HasPrefix(e, child+"/") {
			if e != child || len(d.k.readProcs(e)) > 0 {
				return fmt.Errorf("rmdir %s: %w", name, unix.EBUSY)
			}
		}
	}
	ents, _ := os.ReadDir(child)
	for _, e := range ents {
		_ = os.Remove(filepath.Join(child, e.Name()))
	}
	return d.inner.Rmdir(name)
}

func (d *fakeDir) Write(file, data string) error {
	prev, _ := os.ReadFile(filepath.Join(d.path, file))
	if err := d.inner.Write(file, data); err != nil {
		return err
	}
	d.k.mu.Lock()
	defer d.k.mu.Unlock()
	switch file {
	case layout.FileProcs:
		pid, err := strconv.Atoi(strings.TrimSpace(data))
		if err != nil {
			return err
		}
		if d.k.procsWriteErr != nil {
			return d.k.procsWriteErr
		}
		d.k.placeLocked(d.path, pid)
		if f := d.k.onPlace; f != nil {
			f(d.path, pid)
		}
	case layout.FileKill:
		var ended []int
		if f := d.k.onKill; f != nil {
			defer func() {
				for _, p := range ended {
					f(p)
				}
			}()
		}
		d.k.kills[d.path]++
		for _, e := range d.k.dirs() {
			if e == d.path || strings.HasPrefix(e, d.path+"/") {
				var keep []int
				for _, p := range d.k.readProcs(e) {
					if d.k.unkillable[p] {
						keep = append(keep, p)
						continue
					}
					d.k.killed = append(d.k.killed, p)
					ended = append(ended, p)
				}
				d.k.writeProcs(e, keep)
			}
		}
		d.k.recompute()
	case layout.FileSubtreeControl:
		set := strings.Fields(string(prev))
		for _, c := range strings.Fields(data) {
			if n, ok := strings.CutPrefix(c, "+"); ok && !slices.Contains(set, n) {
				set = append(set, n)
			}
		}
		_ = os.WriteFile(filepath.Join(d.path, file), []byte(strings.Join(set, " ")), 0o600)
	}
	return nil
}

// fakeUnit is one transient unit of the fake manager.
type fakeUnit struct {
	path        string
	active      string
	unit, scope map[string]sysdbus.Value
	props       []sysdbus.Property
}

// fakeManager is systemd's manager.
type fakeManager struct {
	k  *fakeCgroupTree
	sp *fakeSpawner

	mu      sync.Mutex
	units   map[string]*fakeUnit
	calls   []string
	starts  []string
	jobs    map[string]string
	nextJob int
	// reject answers StartTransientUnit with the error name when the
	// property is present.
	reject map[string]string
	// jobResult is the scope job's result ("" never removes the job).
	jobResult string
	// override replaces values read back from the scope interface (and
	// unitOverride from the unit interface).
	override, unitOverride map[string]sysdbus.Value
	// getUnitErr fails GetUnit.
	getUnitErr error
	// beforeStart runs before the scope's StartTransientUnit; a non-nil
	// error is returned instead of creating the scope.
	beforeStart func() error
	// probes lists the probe scopes started.
	probes []string
	closed int
}

func newFakeManager(k *fakeCgroupTree, sp *fakeSpawner) *fakeManager {
	return &fakeManager{k: k, sp: sp, units: map[string]*fakeUnit{}, jobs: map[string]string{}, reject: map[string]string{},
		jobResult: "done", override: map[string]sysdbus.Value{}, unitOverride: map[string]sysdbus.Value{}}
}

func (m *fakeManager) record(c string) {
	m.mu.Lock()
	m.calls = append(m.calls, c)
	m.mu.Unlock()
}

// propPIDs returns the pids a property list hands over.
func (m *fakeManager) propPIDs(props []sysdbus.Property) []int {
	var out []int
	for _, p := range props {
		switch v := p.Value.Raw().(type) {
		case []uint32:
			if p.Name == propPIDs {
				for _, x := range v {
					out = append(out, int(x))
				}
			}
		case []dbus.UnixFD:
			if p.Name == propPIDFDs {
				for _, fd := range v {
					out = append(out, m.sp.pidOfFD(int(fd)))
				}
			}
		}
	}
	return out
}

func (m *fakeManager) StartTransientUnit(_ context.Context, name, _ string, props []sysdbus.Property) (string, error) {
	m.record(sysdbus.MethodStartTransientUnit)
	m.mu.Lock()
	if strings.HasPrefix(name, probeUnitPrefix) {
		m.probes = append(m.probes, name)
	}
	for _, p := range props {
		if e := m.reject[p.Name]; e != "" {
			m.mu.Unlock()
			return "", &sysdbus.Error{Name: e, Message: "refused by the fake"}
		}
	}
	if strings.HasPrefix(name, probeUnitPrefix) {
		m.mu.Unlock()
		return "/job/probe", nil
	}
	before := m.beforeStart
	m.mu.Unlock()
	if before != nil {
		if err := before(); err != nil {
			return "", err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.units[name]; ok {
		return "", &sysdbus.Error{Name: sysdbus.ErrUnitExists}
	}
	m.starts = append(m.starts, name)
	u := &fakeUnit{path: "/org/freedesktop/systemd1/unit/" + strings.ReplaceAll(name, ".", "_2e"), active: valueActive,
		unit: map[string]sysdbus.Value{}, scope: map[string]sysdbus.Value{}, props: props}
	for _, p := range props {
		switch p.Name {
		case propRefuseManualStop, propCollectMode, propBefore, propWantsMountsFor:
			u.unit[p.Name] = p.Value
		case propAfter:
			after, _ := p.Value.Strings()
			// systemd adds implicit dependencies.
			u.unit[p.Name] = sysdbus.StringsValue(append([]string{"-.mount", "vrtg.slice", "system.slice"}, after...))
		case propPIDs, propPIDFDs:
		default:
			u.scope[p.Name] = p.Value
		}
	}
	u.scope[propControlGroup] = sysdbus.StringValue("/" + layout.SliceUnit + "/" + name)
	m.units[name] = u
	dir := filepath.Join(m.k.root, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", err
	}
	m.k.initDir(dir)
	for _, pid := range m.propPIDs(props) {
		m.k.place(dir, pid)
	}
	m.nextJob++
	job := fmt.Sprintf("/org/freedesktop/systemd1/job/%d", m.nextJob)
	if m.jobResult != "" {
		m.jobs[job] = m.jobResult
	}
	return job, nil
}

func (m *fakeManager) GetUnit(_ context.Context, name string) (string, error) {
	m.record(sysdbus.MethodGetUnit)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getUnitErr != nil {
		return "", m.getUnitErr
	}
	u, ok := m.units[name]
	if !ok {
		return "", &sysdbus.Error{Name: sysdbus.ErrNoSuchUnit}
	}
	return u.path, nil
}

func (m *fakeManager) Subscribe(context.Context) error { m.record(sysdbus.MethodSubscribe); return nil }
func (m *fakeManager) Unsubscribe(context.Context) error {
	m.record(sysdbus.MethodUnsubscribe)
	return nil
}

func (m *fakeManager) WaitJob(ctx context.Context, job string) (string, error) {
	m.mu.Lock()
	r, ok := m.jobs[job]
	m.mu.Unlock()
	if ok {
		return r, nil
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func (m *fakeManager) unitAt(path string) *fakeUnit {
	for _, u := range m.units {
		if u.path == path {
			return u
		}
	}
	return nil
}

func (m *fakeManager) GetAll(_ context.Context, path, iface string) (map[string]sysdbus.Value, error) {
	m.record(sysdbus.MethodGetAll)
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.unitAt(path)
	if u == nil {
		return nil, &sysdbus.Error{Name: "org.freedesktop.DBus.Error.UnknownObject"}
	}
	src, over := u.scope, m.override
	if iface == sysdbus.InterfaceUnit {
		src, over = u.unit, m.unitOverride
	}
	out := map[string]sysdbus.Value{}
	for k, v := range src {
		out[k] = v
	}
	for k, v := range over {
		out[k] = v
	}
	return out, nil
}

func (m *fakeManager) Get(_ context.Context, path, _, name string) (sysdbus.Value, error) {
	m.record(sysdbus.MethodGet)
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.unitAt(path)
	if u == nil || name != propActiveState {
		return sysdbus.Value{}, &sysdbus.Error{Name: "org.freedesktop.DBus.Error.UnknownProperty"}
	}
	return sysdbus.StringValue(u.active), nil
}

func (m *fakeManager) Close() error {
	m.mu.Lock()
	m.closed++
	m.mu.Unlock()
	return nil
}

func (m *fakeManager) startCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.starts)
}

// scopeUnitProps returns the property list the scope was started with.
func (m *fakeManager) scopeUnitProps() []sysdbus.Property {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u := m.units[layout.ScopeUnit]; u != nil {
		return u.props
	}
	return nil
}

// fakeSpawner starts fake anchors.
type fakeSpawner struct {
	k        *fakeCgroupTree
	mu       sync.Mutex
	next     int
	handles  []*fakeHandle
	stuck    bool
	pidfds   bool
	spawnErr error
}

func (s *fakeSpawner) Spawn(cgroupFD int) (anchor.Handle, error) {
	s.mu.Lock()
	if s.spawnErr != nil {
		s.mu.Unlock()
		return nil, s.spawnErr
	}
	s.next++
	h := &fakeHandle{s: s, pid: 5000 + s.next, pidfd: -1}
	if s.pidfds {
		h.pidfd = 900 + s.next
	}
	s.handles = append(s.handles, h)
	s.mu.Unlock()
	if cgroupFD >= 0 {
		dir, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", cgroupFD))
		if err != nil {
			return nil, err
		}
		s.k.place(dir, h.pid)
	}
	return h, nil
}

func (s *fakeSpawner) pidOfFD(fd int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range s.handles {
		if h.pidfd == fd {
			return h.pid
		}
	}
	return -1
}

// live lists the anchors that have not exited.
func (s *fakeSpawner) live() []*fakeHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*fakeHandle
	for _, h := range s.handles {
		if !h.exited && !slices.Contains(s.k.killed, h.pid) {
			out = append(out, h)
		}
	}
	return out
}

func (s *fakeSpawner) isAnchor(pid int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range s.handles {
		if h.pid == pid {
			return true
		}
	}
	return false
}

// fakeHandle is a fake anchor.
type fakeHandle struct {
	s        *fakeSpawner
	pid      int
	pidfd    int
	anchored bool
	released bool
	exited   bool
}

func (h *fakeHandle) PID() int   { return h.pid }
func (h *fakeHandle) PidFD() int { return h.pidfd }

func (h *fakeHandle) Alive() bool {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return !h.exited
}

func (h *fakeHandle) Anchor() error {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if h.anchored || h.released {
		return errors.New("the lifeline is already closed")
	}
	h.anchored = true
	return nil
}

func (h *fakeHandle) Release(time.Duration) bool {
	h.s.mu.Lock()
	if h.anchored {
		h.s.mu.Unlock()
		return false
	}
	h.released = true
	if h.s.stuck {
		h.s.mu.Unlock()
		return false
	}
	h.exited = true
	h.s.mu.Unlock()
	h.s.k.exit(h.pid)
	return true
}

func (h *fakeHandle) Close() error { return nil }

// fakeMounts is the mount precondition.
type fakeMounts struct {
	mu    sync.Mutex
	err   error
	specs []MountSpec
}

func (f *fakeMounts) Check(specs []MountSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.specs = specs
	return f.err
}

var testBootID = [16]byte{0xb0, 0x07, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
