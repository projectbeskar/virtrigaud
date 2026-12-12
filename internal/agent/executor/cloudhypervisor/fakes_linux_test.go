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

package cloudhypervisor_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
)

// fakeProc is one fake VMM: an in-process cloud-hypervisor API server on
// the VMM's socket, with the VM's state, and the OFD locks it takes on the
// disks at vm.boot (as cloud-hypervisor does).
type fakeProc struct {
	pid    int32
	vm     string
	srv    *http.Server
	spawn  ch.VMSpawn
	serial *os.File

	mu      sync.Mutex
	state   string // "", Created, Running, Shutdown
	cfg     json.RawMessage
	locks   []*os.File
	exited  bool
	reboots int
}

// fakeVMM is the VMM interface over fake VMMs. Fault knobs are set by the
// tests.
type fakeVMM struct {
	t *testing.T

	mu       sync.Mutex
	procs    map[string]*fakeProc
	leaves   map[string]uint64
	nextPID  int32
	spawns   int // successful spawns
	attempts int // spawn calls
	kills    int
	removes  int
	// populated counts spawns refused because a VMM of the VM lived.
	populated int

	// Faults.
	findErr      error
	findUIDs     []uint32
	removeErr    error
	killNoop     bool // Kill answers nil and kills nothing
	ignoreButton bool // the guest ignores the power button
	infoHang     bool // vm.info never answers
	infoStatus   int  // vm.info answers this status
	infoHuge     bool // vm.info answers an oversized body
	failCreate   bool // vm.create answers 500
	failSpawn    bool // the spawn fails with no process started (the helper died during it)
	noLock       bool // vm.boot takes no disk lock
	lastSpawn    ch.VMSpawn
	lastSocket   string
}

func newFakeVMM(t *testing.T) *fakeVMM {
	return &fakeVMM{t: t, procs: map[string]*fakeProc{}, leaves: map[string]uint64{}, nextPID: 1000}
}

var _ ch.VMM = (*fakeVMM)(nil)

func (f *fakeVMM) EnsureLeaf(_ context.Context, vm string, uid uint32, mem uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if uid == 0 {
		return errors.New("fake: no VM uid")
	}
	f.leaves[vm] = mem
	return nil
}

func (f *fakeVMM) Spawn(_ context.Context, s ch.VMSpawn) (ch.Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if f.failSpawn {
		return ch.Process{}, errors.New("fake: the helper connection closed during SPAWN")
	}
	if _, ok := f.leaves[s.VMUID]; !ok {
		return ch.Process{}, errors.New("fake: no leaf")
	}
	if _, ok := f.procs[s.VMUID]; ok {
		f.populated++
		return ch.Process{}, errors.New("fake: the leaf is populated")
	}
	if s.Serial == nil || s.Log == nil {
		return ch.Process{}, errors.New("fake: no serial or log pipe")
	}
	// Like the helper: the serial output and the log must be pipes, never
	// files; and non-blocking write ends, so that a full pipe never stalls
	// the VMM.
	for _, f := range []*os.File{s.Serial, s.Log} {
		if fi, err := f.Stat(); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			return ch.Process{}, errors.New("fake: the serial output or the log is not a pipe")
		}
		raw, err := rawFD(f)
		if err != nil {
			return ch.Process{}, err
		}
		if fl, err := unix.FcntlInt(uintptr(raw), unix.F_GETFL, 0); err != nil || fl&unix.O_NONBLOCK == 0 {
			return ch.Process{}, errors.New("fake: the serial output or the log is a blocking write end")
		}
	}
	serial, err := dupFile(s.Serial)
	if err != nil {
		return ch.Process{}, err
	}
	f.nextPID++
	p := &fakeProc{pid: f.nextPID, vm: s.VMUID, spawn: s, serial: serial}
	if s.APIListener == nil {
		_ = serial.Close()
		return ch.Process{}, errors.New("fake: no API listener")
	}
	// The VMM serves the agent's listening socket (--api-socket fd=N),
	// never listening itself.
	ln, err := net.FileListener(s.APIListener)
	if err != nil {
		_ = serial.Close()
		return ch.Process{}, err
	}
	f.lastSocket = ln.Addr().String()
	p.srv = &http.Server{Handler: f.handler(p)} // #nosec G112 -- a test server on a unix socket
	go func() { _ = p.srv.Serve(ln) }()
	f.procs[s.VMUID] = p
	f.spawns++
	f.lastSpawn = s
	return ch.Process{PID: p.pid, StartTime: uint64(p.pid) * 7}, nil
}

// rawFD reads f's descriptor number without (*os.File).Fd, which would make
// a non-blocking descriptor blocking.
func rawFD(f *os.File) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return -1, err
	}
	fd := -1
	if err := rc.Control(func(u uintptr) { fd = int(u) }); err != nil {
		return -1, err
	}
	return fd, nil
}

func dupFile(f *os.File) (*os.File, error) {
	raw, err := rawFD(f)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Dup(raw)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), f.Name()), nil
}

func (f *fakeVMM) Find(_ context.Context, vm string, uid uint32) (ch.Process, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findUIDs = append(f.findUIDs, uid)
	if f.findErr != nil {
		return ch.Process{}, false, f.findErr
	}
	p, ok := f.procs[vm]
	if !ok {
		return ch.Process{}, false, nil
	}
	// Like the real adapter: a process of another uid is unknown.
	if p.spawn.UnixUID != uid {
		return ch.Process{}, false, fmt.Errorf("fake: the VMM of %s runs as %d, not %d", vm, p.spawn.UnixUID, uid)
	}
	return ch.Process{PID: p.pid, StartTime: uint64(p.pid) * 7}, true, nil
}

// present reports whether a process lives in vm's leaf, whatever its uid
// (the fake storage's own view).
func (f *fakeVMM) present(vm string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.procs[vm]
	return ok
}

func (f *fakeVMM) Remove(_ context.Context, vm string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return f.removeErr
	}
	if _, ok := f.procs[vm]; ok {
		return errors.New("fake: the leaf is populated")
	}
	delete(f.leaves, vm)
	f.removes++
	return nil
}

// hasLeaf reports whether vm's leaf exists.
func (f *fakeVMM) hasLeaf(vm string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.leaves[vm]
	return ok
}

func (f *fakeVMM) removeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.removes
}

func (f *fakeVMM) Kill(ctx context.Context, vm string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	f.kills++
	noop := f.killNoop
	p := f.procs[vm]
	f.mu.Unlock()
	if noop || p == nil {
		return nil
	}
	f.exit(p)
	return nil
}

// exit ends p: its locks and serial descriptor are closed and its server
// stops.
func (f *fakeVMM) exit(p *fakeProc) {
	f.mu.Lock()
	if f.procs[p.vm] == p {
		delete(f.procs, p.vm)
	}
	f.mu.Unlock()
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return
	}
	p.exited = true
	for _, l := range p.locks {
		_ = l.Close()
	}
	p.locks = nil
	_ = p.serial.Close()
	p.mu.Unlock()
	go func() { _ = p.srv.Close() }()
}

func (f *fakeVMM) proc(vm string) *fakeProc {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.procs[vm]
}

func (f *fakeVMM) knobs(fn func(f *fakeVMM)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeVMM) counts() (spawns, attempts, kills, populated int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spawns, f.attempts, f.kills, f.populated
}

func (f *fakeVMM) stopAll() {
	f.mu.Lock()
	var ps []*fakeProc
	for _, p := range f.procs {
		ps = append(ps, p)
	}
	f.mu.Unlock()
	for _, p := range ps {
		f.exit(p)
	}
}

// lockDisks takes an OFD lock on every disk of the VM's configuration (a
// write lock, a read lock for a read-only disk), as cloud-hypervisor does
// when it opens them at vm.boot.
func lockDisks(cfg json.RawMessage) ([]*os.File, error) {
	var c ch.VMConfig
	if err := json.Unmarshal(cfg, &c); err != nil {
		return nil, err
	}
	var out []*os.File
	for _, d := range c.Disks {
		flag, typ := os.O_RDWR, int16(unix.F_WRLCK)
		if d.ReadOnly {
			flag, typ = os.O_RDONLY, unix.F_RDLCK
		}
		fh, err := os.OpenFile(d.Path, flag, 0) // #nosec G304 -- a test file
		if err != nil {
			return nil, err
		}
		lk := unix.Flock_t{Type: typ}
		if err := unix.FcntlFlock(fh.Fd(), unix.F_OFD_SETLK, &lk); err != nil {
			_ = fh.Close()
			return nil, err
		}
		out = append(out, fh)
	}
	return out, nil
}

func (f *fakeVMM) handler(p *fakeProc) http.Handler {
	mux := http.NewServeMux()
	knob := func(fn func() bool) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return fn()
	}
	mux.HandleFunc("GET /api/v1/vmm.ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"version":"v54.0","pid":%d}`, p.pid)
	})
	mux.HandleFunc("PUT /api/v1/vm.create", func(w http.ResponseWriter, r *http.Request) {
		if knob(func() bool { return f.failCreate }) {
			http.Error(w, "create refused", http.StatusInternalServerError)
			return
		}
		b, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state != "" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		p.cfg, p.state = b, ch.StateCreated
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.boot", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state != ch.StateCreated && p.state != ch.StateShutdown {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if !knob(func() bool { return f.noLock }) {
			locks, err := lockDisks(p.cfg)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			p.locks = locks
		}
		p.state = ch.StateRunning
		_, _ = p.serial.WriteString("fake firmware: booting " + p.vm + "\n")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/vm.info", func(w http.ResponseWriter, r *http.Request) {
		var hang, huge bool
		var status int
		knob(func() bool { hang, huge, status = f.infoHang, f.infoHuge, f.infoStatus; return false })
		switch {
		case hang:
			<-r.Context().Done()
			return
		case status != 0:
			w.WriteHeader(status)
			return
		case huge:
			_, _ = w.Write([]byte(`{"state":"Running","pad":"` + strings.Repeat("x", ch.MaxResponseBytes) + `"}`))
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"state":%q,"config":%s,"memory_actual_size":1}`, p.state, p.cfg)
	})
	mux.HandleFunc("PUT /api/v1/vm.power-button", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		st := p.state
		p.mu.Unlock()
		if st != ch.StateRunning {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		if !knob(func() bool { return f.ignoreButton }) {
			// The guest powers off: the VMM exits.
			go f.exit(p)
		}
	})
	mux.HandleFunc("PUT /api/v1/vm.reboot", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state != ch.StateRunning {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		p.reboots++
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vmm.shutdown", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		go f.exit(p)
	})
	return mux
}

// fakeStorage is the executor's storage over plain files: a binding is a
// root disk and a seed in a directory, with its VM uid; Boot refuses while
// the fake VMM finds a VMM of the VM (the fence), and its handle checks the
// VMM's locks with F_OFD_GETLK like the real one.
type fakeStorage struct {
	dir string
	vmm *fakeVMM

	mu       sync.Mutex
	bindings map[string]fakeBinding
	prepared map[string]bool
	boots    int
	open     int // handles neither released nor aborted
	released int
	aborted  int
	live     []*fakeHandle
	// notPerformed makes a prepare with a request fail definitely, nothing
	// of the binding made (a pool not ready, no space, an image failure).
	notPerformed bool
}

// crash drops every open handle, as the death of the agent's process does
// (its descriptors and its binding lock go with it).
func (s *fakeStorage) crash() {
	s.mu.Lock()
	live := s.live
	s.live = nil
	s.mu.Unlock()
	for _, h := range live {
		h.once.Do(func() {
			h.closeFiles()
			s.mu.Lock()
			s.open--
			s.mu.Unlock()
		})
	}
}

type fakeBinding struct {
	binding string
	uid     uint32
}

func newFakeStorage(t *testing.T, vmm *fakeVMM) *fakeStorage {
	return &fakeStorage{dir: t.TempDir(), vmm: vmm, bindings: map[string]fakeBinding{}, prepared: map[string]bool{}}
}

var _ ch.Storage = (*fakeStorage)(nil)

func refKey(ref binding.StepRef) string { return hex.EncodeToString(ref.OpID) + fmt.Sprint(ref.Step) }

func (s *fakeStorage) vmDir(vm string) string { return filepath.Join(s.dir, vm) }

func (s *fakeStorage) PrepareBinding(_ context.Context, ref binding.StepRef, spec *binding.BindingSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if spec == nil {
		if s.prepared[refKey(ref)] {
			return nil
		}
		return errors.New("fake storage: no request")
	}
	if s.notPerformed {
		return fmt.Errorf("fake storage: no space: %w", executor.ErrNotPerformed)
	}
	if err := os.MkdirAll(s.vmDir(spec.VMUID), 0o700); err != nil {
		return err
	}
	for name, size := range map[string]int64{"disk.raw": 1 << 16, "seed.iso": 4096} {
		if err := os.WriteFile(filepath.Join(s.vmDir(spec.VMUID), name), make([]byte, size), 0o600); err != nil {
			return err
		}
	}
	s.bindings[spec.VMUID] = fakeBinding{binding: hex.EncodeToString(spec.BindingID), uid: spec.VMUnixUID}
	s.prepared[refKey(ref)] = true
	return nil
}

func (s *fakeStorage) ResolvePrepare(_ context.Context, ref binding.StepRef) (executor.Evidence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prepared[refKey(ref)] {
		return executor.EvidencePresent, nil
	}
	return executor.EvidenceAbsent, nil
}

func (s *fakeStorage) DeleteBinding(_ context.Context, _ binding.StepRef, vm string, _ []byte) error {
	if s.vmm.present(vm) {
		return errors.New("fake storage: a VMM runs")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bindings, vm)
	return os.RemoveAll(s.vmDir(vm))
}

func (s *fakeStorage) DeleteGoal(_ context.Context, _ binding.StepRef, vm string, _ []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.bindings[vm]
	return !ok, nil
}

func (s *fakeStorage) Traces(_ context.Context, op executor.Operation) (executor.Trace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bindings[op.VMUID]
	return executor.Trace{Placement: ok && b.binding == hex.EncodeToString(op.BindingID)}, nil
}

func (s *fakeStorage) Boot(_ context.Context, vm string, b []byte, uid uint32) (ch.BootHandle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.boots++
	fb, ok := s.bindings[vm]
	switch {
	case !ok || fb.binding != hex.EncodeToString(b):
		return nil, fmt.Errorf("%w: fake storage: no binding", executor.ErrNotPerformed)
	case fb.uid != uid:
		return nil, fmt.Errorf("%w: fake storage: another VM uid", executor.ErrNotPerformed)
	}
	if s.vmm.present(vm) {
		return nil, fmt.Errorf("%w: fake storage: a VMM of the VM is present", executor.ErrNotPerformed)
	}
	h := &fakeHandle{s: s, disks: []binding.Attachment{
		{ID: "root", Path: filepath.Join(s.vmDir(vm), "disk.raw"), Size: 1 << 16},
		{ID: "seed", Path: filepath.Join(s.vmDir(vm), "seed.iso"), ReadOnly: true, Size: 4096},
	}}
	for _, d := range h.disks {
		f, err := os.Open(d.Path) // #nosec G304 -- a test file
		if err != nil {
			h.closeFiles()
			return nil, fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		h.files = append(h.files, f)
	}
	s.open++
	s.live = append(s.live, h)
	return h, nil
}

func (s *fakeStorage) handles() (boots, open, released, aborted int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boots, s.open, s.released, s.aborted
}

func (s *fakeStorage) has(vm string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.bindings[vm]
	return ok
}

type fakeHandle struct {
	s         *fakeStorage
	disks     []binding.Attachment
	files     []*os.File
	once      sync.Once
	confirmed bool
}

func (h *fakeHandle) Disks() []binding.Attachment { return h.disks }

func (h *fakeHandle) ConfirmLocked(ctx context.Context) error {
	for {
		all := true
		for _, f := range h.files {
			lk := unix.Flock_t{Type: unix.F_WRLCK}
			if err := unix.FcntlFlock(f.Fd(), unix.F_OFD_GETLK, &lk); err != nil {
				return err
			}
			if lk.Type == unix.F_UNLCK {
				all = false
			}
		}
		if all {
			h.confirmed = true
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("fake handle: not locked: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (h *fakeHandle) closeFiles() {
	for _, f := range h.files {
		_ = f.Close()
	}
}

func (h *fakeHandle) Release() error {
	if !h.confirmed {
		return binding.ErrNotConfirmed
	}
	h.once.Do(func() {
		h.closeFiles()
		h.s.mu.Lock()
		h.s.open--
		h.s.released++
		h.s.mu.Unlock()
	})
	return nil
}

func (h *fakeHandle) Abort() {
	h.once.Do(func() {
		h.closeFiles()
		h.s.mu.Lock()
		h.s.open--
		h.s.aborted++
		h.s.mu.Unlock()
	})
}

// shortDir is a short temporary directory (a unix socket path is at most
// 107 bytes).
func shortDir(t *testing.T) string {
	t.Helper()
	// Not under the shared temporary directory: the executor refuses a
	// runtime directory below a directory others can write.
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	d, err := os.MkdirTemp(home, ".chx")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}
