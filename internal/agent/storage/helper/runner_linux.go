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

// Package helper is the storage side of the privileged helper workloads
// (development builds only): the runner that runs qemu-img through the vmm
// helper and the pinned launcher, on files the agent owns.
//
// # The slot ACL lifecycle
//
// qemu-img reopens the files it is given through /proc/self/fd/N. That
// reopen is a fresh permission check with the workload's credentials (the
// operation's slot uid), not the agent's, and the files are agent-owned
// 0600; the parent directories need no search permission, because the
// magic link skips the path walk. So for each run the runner:
//
//  1. reserves the operation's slot (RESERVE_SLOT) and learns its uid;
//  2. sets, on its own descriptors, the complete access ACL
//     {user::rw-, user:<slot>:r--, group::---, mask::r--, other::---} on
//     the source and {user::rw-, user:<slot>:rw-, group::---, mask::rw-,
//     other::---} on the output, never a default ACL, reads it back and
//     syncs both files;
//  3. spawns the workload (SPAWN) with fd 3 the source O_RDONLY and fd 4
//     the output O_RDWR, and waits (WAIT) until it exited;
//  4. before it returns anything a caller could hash or publish, resets
//     both files' mode to 0600 (with the ACL still present this sets the
//     mask to nothing, so no instant grants the group bits the old mask),
//     removes the access ACL, and verifies on each descriptor that no access
//     ACL is left, the mode grants nothing to the group or others and the
//     agent owns it; any deviation is ErrACLResidue, and the output must be
//     discarded, never published. It then checks that neither file's size
//     changed (ErrFileChanged: discard the output too);
//  5. kills (a no-op once the workload exited) and releases the
//     operation's helper leaf (KILL_HELPERS, which releases the slot, then
//     REMOVE_LEAF).
//
// A run that fails or is cancelled before the workload exited kills the
// helper leaf first, through the real fence, and then removes the ACLs: the
// files are never returned while a process of the slot uid may hold them.
// Every run is bounded in wall-clock time (MaxRunTime, or the context's
// earlier deadline).
//
// Before anything runs, the runner refuses a qcow2 source whose header names
// a backing file or an external data file (ErrSourceRefused): qemu-img would
// open those by path. It also refuses an encrypted image (a crypt method
// other than none), a header marked dirty or corrupt, or one with an
// incompatible feature bit qemu does not know. The convert
// profile also disables the backing chain and Landlock refuses any open
// beyond the passed files, so this is the first of three controls, and the
// only one that reports a clear reason.
//
// A runner exists only next to the real fence. Recovery kills an
// operation's helper leaf before it removes anything a helper may have
// written, and the default fence (vmmfence.Unknown) answers that kill with
// success because, without a fence, no helper can run. New therefore takes
// the real fence by type (*vmmfence.Scope) and refuses a nil one, so a
// runner can never be wired next to a fence whose helper kill does nothing;
// a Scope not built by vmmfence.NewScope is refused too.
package helper

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// Errors.
var (
	// ErrNoFence: a runner was asked for without the real fence.
	ErrNoFence = errors.New("a helper runner needs the real VMM fence")
	// ErrNoHelper: a runner was asked for without the vmm helper.
	ErrNoHelper = errors.New("a helper runner needs the vmm helper")
	// ErrBadRequest: the request is not one the runner runs (unknown
	// workload, missing or misshapen file, parameter out of range).
	ErrBadRequest = errors.New("a malformed helper workload request")
	// ErrWorkloadFailed: the workload exited non-zero or was killed by a
	// signal (an rlimit, the agent's deadline).
	ErrWorkloadFailed = errors.New("the helper workload failed")
	// ErrACLResidue: a file could not be returned to agent-only access (no
	// access ACL, mode 0600, agent-owned). The output must be discarded.
	ErrACLResidue = errors.New("a helper workload's file still grants access beyond the agent; discard the output")
	// ErrFileChanged: a file's size differs after the run from before it
	// (qemu-img neither truncates nor extends the pre-sized output). The
	// output must be discarded.
	ErrFileChanged = errors.New("a helper workload changed a file's size; discard the output")
	// ErrSourceRefused: the source is not a qcow2 image, or its header names
	// a backing file or an external data file.
	ErrSourceRefused = errors.New("the source image is refused")
	// ErrNoGate: a runner was asked for without a pool gate.
	ErrNoGate = errors.New("a helper runner needs a pool gate")
	// ErrPoolNotCovered: the workload's pool is not one the VM scope is
	// ordered after (or the scope is not verified); nothing was spawned.
	ErrPoolNotCovered = errors.New("the VM scope is not ordered after the workload's pool")
	// ErrPoolMismatch: a workload file does not live on the device of the
	// pool the request names; nothing was spawned.
	ErrPoolMismatch = errors.New("a helper workload's file is not on the named pool")
)

// PoolGate decides whether a workload may be spawned onto a pool: the
// agent's gate answers nil only for a pool whose mount the verified VM scope
// is ordered after, so no workload holding a pool's files can outlive that
// pool's mount at shutdown.
type PoolGate interface {
	// SpawnAllowed returns nil when a workload may run on the pool.
	SpawnAllowed(pool string) error
	// PoolDevice returns the device number of the pool's mount: every
	// file of a workload on the pool must be on it.
	PoolDevice(pool string) (uint64, error)
}

// Workload is a helper workload the runner runs.
type Workload uint8

// The workloads.
const (
	// QemuImgInfo describes the source (stdout: qemu-img's JSON).
	QemuImgInfo Workload = iota + 1
	// QemuImgConvert converts the source into the pre-sized raw output.
	QemuImgConvert
)

// Output caps: the bytes of the workload's stdout and stderr the runner
// keeps (the rest is read and dropped, so the workload never blocks on a
// full pipe).
const (
	// InfoStdoutCap caps qemu-img-info's stdout.
	InfoStdoutCap = 1 << 20
	// ConvertStdoutCap caps qemu-img-convert's stdout.
	ConvertStdoutCap = 64 << 10
	// StderrCap caps the stderr of every workload.
	StderrCap = 64 << 10
)

// killTimeout bounds the leaf kill and release of a run whose own context
// is done.
const killTimeout = 30 * time.Second

// drainTimeout bounds the wait for the end of the workload's output once it
// exited.
const drainTimeout = 5 * time.Second

// MaxRunTime bounds a run in wall-clock time when the caller's context has
// no earlier deadline: past it the workload is killed. It is above the
// profiles' CPU limit (3600 s), which bounds a busy conversion first.
const MaxRunTime = 2 * time.Hour

// Request is one helper workload.
type Request struct {
	// OpID is the storage operation the workload belongs to; its leaf is
	// helpers/<OpID in hex>, and its slot is the operation's.
	OpID [16]byte
	// Pool is the pool the workload's files live on. Required: the runner
	// refuses a pool its gate does not allow.
	Pool string
	// Workload is what runs.
	Workload Workload
	// Format is the source format, one of profile.QemuImgSourceFormats.
	Format string
	// Source is the source file, opened O_RDONLY: regular, owned by the
	// agent, mode with no group or other permission.
	Source *os.File
	// Output is the output file (QemuImgConvert only), opened O_RDWR,
	// pre-sized to the image's virtual size: regular, owned by the agent,
	// mode with no group or other permission.
	Output *os.File
	// OutputSize is the output's size cap (QemuImgConvert only), the
	// workload's RLIMIT_FSIZE.
	OutputSize uint64
}

// Result is a workload's outcome.
type Result struct {
	// ExitCode is the workload's exit status; Signal the signal that
	// killed it (0: none).
	ExitCode, Signal int32
	// Stdout and Stderr are the first bytes of the workload's output, up
	// to the caps; the caller parses them into fixed fields and never logs
	// them verbatim.
	Stdout, Stderr []byte
	// FilterID and LandlockABI are what the launcher reported.
	FilterID    string
	LandlockABI uint32
	// PostExecSampled: the helper sampled the running workload.
	PostExecSampled bool
}

// Runner runs helper workloads.
type Runner interface {
	// Run runs one workload to its end. A nil error means the workload
	// exited 0 and its files are back to agent-only access.
	Run(ctx context.Context, req Request) (Result, error)
}

// Helper is the vmm helper's verbs the runner uses (*client.Client).
type Helper interface {
	// ReserveSlot reserves the operation's slot.
	ReserveSlot(ctx context.Context, op []byte) (client.Slot, error)
	// Spawn starts the workload.
	Spawn(ctx context.Context, r client.SpawnRequest) (client.Started, error)
	// Wait waits for the operation's workload.
	Wait(ctx context.Context, op []byte, timeout time.Duration) (client.WaitResult, error)
	// RemoveLeaf removes an empty leaf.
	RemoveLeaf(ctx context.Context, gen uint64, k layout.Kind, name string) error
}

var _ Helper = (*client.Client)(nil)

// fileOps are the descriptor calls of the ACL lifecycle (tests fake them).
type fileOps struct {
	setACL    func(fd int, b []byte) error
	getACL    func(fd int) ([]byte, error)
	removeACL func(fd int) error
	fchmod    func(fd int, mode uint32) error
	fstat     func(fd int) (fileInfo, error)
	fsync     func(fd int) error
	pread     func(fd int, b []byte, off int64) (int, error)
	accMode   func(fd int) (int, error)
	euid      func() int
}

// fileInfo is what the runner reads of a descriptor.
type fileInfo struct {
	mode  uint32
	uid   uint32
	nlink uint64
	dev   uint64
	ino   uint64
	size  int64
}

// runner is the vmm-helper-backed Runner.
type runner struct {
	h     Helper
	fence *vmmfence.Scope
	gate  PoolGate
	ops   fileOps
	// maxRun is MaxRunTime (tests shorten it).
	maxRun time.Duration
}

// New returns a runner over the vmm helper, next to the real fence, that
// spawns only onto the pools gate allows.
func New(h Helper, gate PoolGate, fence *vmmfence.Scope) (Runner, error) {
	return newRunner(h, gate, fence, osFileOps())
}

func newRunner(h Helper, gate PoolGate, fence *vmmfence.Scope, ops fileOps) (*runner, error) {
	if !fence.Valid() && !guard.Off(guard.RunnerRequiresFence) {
		return nil, ErrNoFence
	}
	if h == nil {
		return nil, ErrNoHelper
	}
	if gate == nil {
		return nil, ErrNoGate
	}
	return &runner{h: h, fence: fence, gate: gate, ops: ops, maxRun: MaxRunTime}, nil
}

// spec is a workload's compiled shape: its profile and how to fill it.
type spec struct {
	prof      *profile.Profile
	pbProfile pb.Profile
	stdoutCap int
}

// specOf returns the profile a workload runs.
func specOf(w Workload) (spec, error) {
	var id uint16
	s := spec{}
	switch w {
	case QemuImgInfo:
		id, s.pbProfile, s.stdoutCap = profile.IDQemuImgInfo, pb.Profile_PROFILE_QEMU_IMG_INFO, InfoStdoutCap
	case QemuImgConvert:
		id, s.pbProfile, s.stdoutCap = profile.IDQemuImgConvert, pb.Profile_PROFILE_QEMU_IMG_CONVERT, ConvertStdoutCap
	default:
		return spec{}, fmt.Errorf("%w: workload %d", ErrBadRequest, w)
	}
	for _, p := range profile.All() {
		if p.ID == id && !p.TestOnly {
			s.prof = &p
			return s, nil
		}
	}
	return spec{}, fmt.Errorf("%w: no profile %d in this build", ErrBadRequest, id)
}

// params builds the profile's typed parameters from the request.
func (s spec) params(req Request) ([]client.SpawnParam, error) {
	var out []client.SpawnParam
	for i, sl := range s.prof.Slots {
		slot := uint32(i) // #nosec G115 -- at most profile.MaxSlots
		switch sl.Name {
		case "format":
			k := slices.Index(sl.Values, req.Format)
			if k < 0 {
				return nil, fmt.Errorf("%w: source format %q", ErrBadRequest, req.Format)
			}
			out = append(out, client.SpawnParam{Slot: slot, Enum: uint32(k), IsEnum: true}) // #nosec G115 -- at most 16 values
		case "size":
			if req.OutputSize < sl.Min || req.OutputSize > sl.Max {
				return nil, fmt.Errorf("%w: output size %d outside [%d, %d]", ErrBadRequest, req.OutputSize, sl.Min, sl.Max)
			}
			out = append(out, client.SpawnParam{Slot: slot, Number: req.OutputSize})
		default:
			return nil, fmt.Errorf("%w: the profile's slot %q is not one the runner fills", ErrBadRequest, sl.Name)
		}
	}
	return out, nil
}

// files returns the request's profile files in order and what was read of
// them, checked against the profile: regular, the declared access mode,
// agent-owned, a single link, a mode with no group or other permission, and
// no two of them the same file.
func (r *runner) files(s spec, req Request) ([]*os.File, []fileInfo, error) {
	given := []*os.File{req.Source}
	if req.Output != nil {
		given = append(given, req.Output)
	}
	if len(given) != len(s.prof.FDs) || slices.Contains(given, nil) {
		return nil, nil, fmt.Errorf("%w: %s takes %d files, got %d", ErrBadRequest, s.prof.Name, len(s.prof.FDs), len(given))
	}
	infos := make([]fileInfo, len(given))
	for i, f := range given {
		want := s.prof.FDs[i]
		fd := int(f.Fd()) // #nosec G115 -- a descriptor number
		st, err := r.ops.fstat(fd)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: stat file %d: %w", ErrBadRequest, i, err)
		}
		acc, err := r.ops.accMode(fd)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: access mode of file %d: %w", ErrBadRequest, i, err)
		}
		switch {
		case st.mode&modeTypeMask != modeRegular:
			return nil, nil, fmt.Errorf("%w: file %d is not a regular file", ErrBadRequest, i)
		case acc != int(want.Access):
			return nil, nil, fmt.Errorf("%w: file %d is open with access mode %d, the profile needs %d", ErrBadRequest, i, acc, want.Access)
		case int(st.uid) != r.ops.euid():
			return nil, nil, fmt.Errorf("%w: file %d is owned by uid %d, not the agent", ErrBadRequest, i, st.uid)
		case st.nlink != 1:
			return nil, nil, fmt.Errorf("%w: file %d has %d links", ErrBadRequest, i, st.nlink)
		case st.mode&0o077 != 0:
			return nil, nil, fmt.Errorf("%w: file %d is mode %o, which grants the group or others", ErrBadRequest, i, st.mode&0o7777)
		}
		for j := range i {
			if infos[j].dev == st.dev && infos[j].ino == st.ino {
				return nil, nil, fmt.Errorf("%w: files %d and %d are the same file", ErrBadRequest, j, i)
			}
		}
		infos[i] = st
	}
	return given, infos, nil
}

// The qcow2 header fields the source check reads (big-endian; version 3
// adds the feature bit fields).
const (
	qcow2Magic         = 0x514649fb // "QFI\xfb"
	qcow2HeaderV2Bytes = 72
	qcow2HeaderV3Bytes = 104
	qcow2BackingOffset = 8  // u64 backing_file_offset
	qcow2BackingSize   = 16 // u32 backing_file_size
	qcow2CryptMethod   = 32 // u32 crypt_method (0: none)
	qcow2Incompatible  = 72 // u64 incompatible_features (version 3)
	qcow2ExternalData  = 1 << 2
	// qcow2Dirty and qcow2Corrupt are the dirty and corrupt incompatible
	// bits; qcow2KnownIncompatible are every bit qemu knows (dirty, corrupt,
	// external data, compression type, extended L2).
	qcow2Dirty             = 1 << 0
	qcow2Corrupt           = 1 << 1
	qcow2KnownIncompatible = 0x1f
	qcow2MinVersion        = 2
	qcow2MaxVersion        = 3
	qcow2VersionOffset     = 4
	qcow2MagicOffset       = 0
	qcow2SourceFormatID    = "qcow2"
)

// checkSource refuses a qcow2 source that is not a qcow2 image of a known
// version, or whose header names a backing file or an external data file:
// qemu-img would open either by path. It reads the header through the
// descriptor, before the slot uid can reach the file.
func (r *runner) checkSource(format string, src *os.File) error {
	if format != qcow2SourceFormatID {
		return nil
	}
	h := make([]byte, qcow2HeaderV3Bytes)
	n, err := r.ops.pread(int(src.Fd()), h, 0) // #nosec G115 -- a descriptor number
	if err != nil {
		return fmt.Errorf("%w: read the qcow2 header: %w", ErrSourceRefused, err)
	}
	if n < qcow2HeaderV2Bytes || binary.BigEndian.Uint32(h[qcow2MagicOffset:]) != qcow2Magic {
		return fmt.Errorf("%w: not a qcow2 image", ErrSourceRefused)
	}
	v := binary.BigEndian.Uint32(h[qcow2VersionOffset:])
	switch {
	case v < qcow2MinVersion || v > qcow2MaxVersion:
		return fmt.Errorf("%w: qcow2 version %d", ErrSourceRefused, v)
	case binary.BigEndian.Uint32(h[qcow2CryptMethod:]) != 0:
		return fmt.Errorf("%w: the image is encrypted", ErrSourceRefused)
	case binary.BigEndian.Uint64(h[qcow2BackingOffset:]) != 0 || binary.BigEndian.Uint32(h[qcow2BackingSize:]) != 0:
		return fmt.Errorf("%w: the image names a backing file", ErrSourceRefused)
	case v == qcow2MaxVersion && n < qcow2HeaderV3Bytes:
		return fmt.Errorf("%w: a truncated qcow2 version 3 header", ErrSourceRefused)
	case v == qcow2MaxVersion && binary.BigEndian.Uint64(h[qcow2Incompatible:])&qcow2ExternalData != 0:
		return fmt.Errorf("%w: the image keeps its data in an external data file", ErrSourceRefused)
	case v == qcow2MaxVersion && binary.BigEndian.Uint64(h[qcow2Incompatible:])&^qcow2KnownIncompatible != 0:
		return fmt.Errorf("%w: an incompatible feature qemu does not know", ErrSourceRefused)
	case v == qcow2MaxVersion && binary.BigEndian.Uint64(h[qcow2Incompatible:])&(qcow2Dirty|qcow2Corrupt) != 0:
		return fmt.Errorf("%w: the image is marked dirty or corrupt", ErrSourceRefused)
	}
	return nil
}

// slotACL is the complete access ACL of a file the slot uid may reach with
// the profile's access mode.
func slotACL(uid uint32, a profile.Access) fsx.ACL {
	perm := fsx.PermR
	if a == profile.AccessReadWrite {
		perm |= fsx.PermW
	}
	return fsx.ModelAFileACL(uid, perm)
}

// grant sets each file's slot ACL, reads it back and syncs the file.
func (r *runner) grant(s spec, files []*os.File, uid uint32) error {
	for i, f := range files {
		fd := int(f.Fd()) // #nosec G115 -- a descriptor number
		want := slotACL(uid, s.prof.FDs[i].Access)
		if err := r.ops.setACL(fd, fsx.EncodeACL(want)); err != nil {
			return fmt.Errorf("set the slot ACL on file %d: %w", i, err)
		}
		raw, err := r.ops.getACL(fd)
		if err != nil {
			return fmt.Errorf("read back the slot ACL of file %d: %w", i, err)
		}
		got, err := fsx.DecodeACL(raw)
		if err != nil || !got.Equal(want) {
			return fmt.Errorf("file %d carries ACL %v, not %v (%v)", i, got, want, err)
		}
		if err := r.ops.fsync(fd); err != nil {
			return fmt.Errorf("sync file %d: %w", i, err)
		}
	}
	return nil
}

// revoke resets each file's mode to 0600, removes its access ACL and
// verifies agent-only access: no access ACL, no group or other permission,
// owned by the agent. Every file is attempted; any deviation is
// ErrACLResidue.
func (r *runner) revoke(files []*os.File) error {
	if guard.Off(guard.RunnerACLRemovedBeforePublish) {
		return nil
	}
	var errs []error
	for i, f := range files {
		fd := int(f.Fd()) // #nosec G115 -- a descriptor number
		// The mode first: with the ACL still present, fchmod sets the mask
		// (the group bits) to nothing, so removing the ACL afterwards never
		// leaves the group bits at the old mask, even for an instant.
		if err := r.ops.fchmod(fd, agentOnlyMode); err != nil {
			errs = append(errs, fmt.Errorf("reset the mode of file %d: %w", i, err))
		}
		if err := r.ops.removeACL(fd); err != nil && !errors.Is(err, fsx.ErrNoAttr) {
			errs = append(errs, fmt.Errorf("remove the access ACL of file %d: %w", i, err))
		}
		if err := r.agentOnly(fd); err != nil {
			errs = append(errs, fmt.Errorf("file %d: %w", i, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrACLResidue, errors.Join(errs...))
	}
	return nil
}

// agentOnly verifies one descriptor: no access ACL, mode & 077 == 0, owned
// by the agent.
func (r *runner) agentOnly(fd int) error {
	if _, err := r.ops.getACL(fd); !errors.Is(err, fsx.ErrNoAttr) {
		return fmt.Errorf("an access ACL is still present (%v)", err)
	}
	st, err := r.ops.fstat(fd)
	if err != nil {
		return err
	}
	if st.mode&0o077 != 0 {
		return fmt.Errorf("mode %o grants the group or others", st.mode&0o7777)
	}
	if int(st.uid) != r.ops.euid() {
		return fmt.Errorf("owned by uid %d, not the agent", st.uid)
	}
	return nil
}

// unchanged checks that no file's size changed during the run.
func (r *runner) unchanged(files []*os.File, before []fileInfo) error {
	for i, f := range files {
		st, err := r.ops.fstat(int(f.Fd())) // #nosec G115 -- a descriptor number
		if err != nil {
			return fmt.Errorf("%w: stat file %d: %w", ErrFileChanged, i, err)
		}
		if st.size != before[i].size {
			return fmt.Errorf("%w: file %d was %d bytes, is %d", ErrFileChanged, i, before[i].size, st.size)
		}
	}
	return nil
}

// capture reads a pipe to its end, keeping the first max bytes.
type capture struct {
	buf  bytes.Buffer
	done chan struct{}
}

func newCapture(rd *os.File, maxBytes int) *capture {
	c := &capture{done: make(chan struct{})}
	go func() {
		defer close(c.done)
		defer func() { _ = rd.Close() }()
		_, _ = io.Copy(&c.buf, io.LimitReader(rd, int64(maxBytes)))
		_, _ = io.Copy(io.Discard, rd)
	}()
	return c
}

// bytes waits for the pipe's end (at most drainTimeout, or until ctx ends)
// and returns the kept bytes, or nil when the end did not come.
func (c *capture) bytes(ctx context.Context) []byte {
	t := time.NewTimer(drainTimeout)
	defer t.Stop()
	select {
	case <-c.done:
		return c.buf.Bytes()
	case <-ctx.Done():
	case <-t.C:
	}
	return nil
}

// Run implements Runner.
func (r *runner) Run(ctx context.Context, req Request) (res Result, err error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	s, err := specOf(req.Workload)
	if err != nil {
		return Result{}, err
	}
	params, err := s.params(req)
	if err != nil {
		return Result{}, err
	}
	files, before, err := r.files(s, req)
	if err != nil {
		return Result{}, err
	}
	if err := r.checkSource(req.Format, req.Source); err != nil {
		return Result{}, err
	}
	// Before anything changes (no slot, no ACL): the pool must be one the
	// VM scope is ordered after.
	if req.Pool == "" {
		return Result{}, fmt.Errorf("%w: no pool", ErrBadRequest)
	}
	if err := r.gate.SpawnAllowed(req.Pool); err != nil && !guard.Off(guard.RunnerMountOrderGate) {
		return Result{}, fmt.Errorf("%w: %w", ErrPoolNotCovered, err)
	}
	// The pool is not taken on trust: every file must be on its device.
	if !guard.Off(guard.RunnerPoolDevice) {
		dev, err := r.gate.PoolDevice(req.Pool)
		if err != nil {
			return Result{}, fmt.Errorf("%w: %w", ErrPoolMismatch, err)
		}
		for i, st := range before {
			if st.dev != dev {
				return Result{}, fmt.Errorf("%w: file %d is on device %d, the pool %s on %d", ErrPoolMismatch, i, st.dev, req.Pool, dev)
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, r.maxRun)
	defer cancel()
	gen, err := r.fence.Generation(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("helper workload: %w", err)
	}
	op := req.OpID[:]
	slot, err := r.h.ReserveSlot(ctx, op)
	if err != nil {
		return Result{}, fmt.Errorf("reserve the operation's slot: %w", err)
	}
	exited := false
	// From here every path revokes the files' access and releases the
	// leaf: the kill first when the workload may still run.
	defer func() {
		if cerr := r.finish(ctx, gen, op, files, before, exited); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()
	if err := r.grant(s, files, slot.UID); err != nil {
		return Result{}, err
	}
	exit, out, err := r.spawnAndWait(ctx, s, req, gen, slot, params, files)
	exited = exit.Exited
	if err != nil {
		return out, err
	}
	out.ExitCode, out.Signal = exit.ExitCode, exit.Signal
	if exit.ExitCode != 0 || exit.Signal != 0 {
		return out, fmt.Errorf("%w: exit status %d, signal %d", ErrWorkloadFailed, exit.ExitCode, exit.Signal)
	}
	return out, nil
}

// spawnAndWait starts the workload and waits until it exited (or ctx ends).
func (r *runner) spawnAndWait(ctx context.Context, s spec, req Request, gen uint64, slot client.Slot,
	params []client.SpawnParam, files []*os.File) (client.WaitResult, Result, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return client.WaitResult{}, Result{}, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return client.WaitResult{}, Result{}, err
	}
	stdout, stderr := newCapture(outR, s.stdoutCap), newCapture(errR, StderrCap)
	fds := make([]int, len(files))
	for i, f := range files {
		fds[i] = int(f.Fd()) // #nosec G115 -- a descriptor number
	}
	st, err := r.h.Spawn(ctx, client.SpawnRequest{
		Op: req.OpID[:], Gen: gen, ReservationID: slot.ReservationID,
		Profile: s.pbProfile, ProfileVersion: uint32(s.prof.Version), Params: params,
		Stdout: int(outW.Fd()), Stderr: int(errW.Fd()), Files: fds, // #nosec G115 -- descriptor numbers
	})
	// The workload holds its own copies of the write ends.
	_ = outW.Close()
	_ = errW.Close()
	if err != nil {
		return client.WaitResult{}, Result{}, fmt.Errorf("spawn the helper workload: %w", err)
	}
	if st.PidFD >= 0 {
		_ = os.NewFile(uintptr(st.PidFD), "pidfd").Close() // #nosec G115 -- a descriptor number
	}
	res := Result{FilterID: st.FilterID, LandlockABI: st.LandlockABI, PostExecSampled: st.PostExecSampled}
	var w client.WaitResult
	for !w.Exited {
		if w, err = r.h.Wait(ctx, req.OpID[:], role.MaxWaitTimeout); err != nil {
			return w, res, fmt.Errorf("wait for the helper workload: %w", err)
		}
	}
	res.Stdout, res.Stderr = stdout.bytes(ctx), stderr.bytes(ctx)
	return w, res, nil
}

// finish ends a run: the leaf kill first when the workload may still run,
// then the files' access revoked and verified, then the leaf killed (a
// no-op once empty) and released with its slot, and removed. It runs on a
// context of its own when the run's is done.
func (r *runner) finish(ctx context.Context, gen uint64, op []byte, files []*os.File, before []fileInfo, exited bool) error {
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
	defer cancel()
	var errs []error
	if !exited {
		if err := r.fence.KillHelpers(kctx, op); err != nil {
			// The workload may still run and hold the files: the access is
			// revoked anyway, but the caller must discard the output
			// (recovery kills the leaf and removes the operation's files).
			errs = append(errs, fmt.Errorf("%w: kill the helper leaf: %w", ErrACLResidue, err))
			return errors.Join(append(errs, r.revoke(files))...)
		}
	}
	if err := r.revoke(files); err != nil {
		errs = append(errs, err)
	}
	if err := r.unchanged(files, before); err != nil {
		errs = append(errs, err)
	}
	if exited {
		if err := r.fence.KillHelpers(kctx, op); err != nil {
			errs = append(errs, fmt.Errorf("release the helper leaf: %w", err))
		}
	}
	leaf, err := layout.HelperLeafName(op)
	if err == nil {
		err = r.h.RemoveLeaf(kctx, gen, layout.KindHelper, leaf)
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("remove the helper leaf: %w", err))
	}
	return errors.Join(errs...)
}
