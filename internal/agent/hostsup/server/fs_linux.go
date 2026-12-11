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

// The filesystem role's verbs: SET_PROJECT_QUOTA, CLEAR_PROJECT_QUOTA and
// RELABEL.
//
// The helper never acts on a descriptor of the agent's (the role receives
// none: role.MaxFDs is 0 for it). A descriptor passed by the agent shares
// the agent's open file description, and with it the agent's OFD locks; the
// helper could release them, or keep them alive by holding the descriptor.
// So for every verb the helper opens the target itself:
//
//  1. The request is validated without any I/O: the pool is a configured
//     one with a configured identity, the path is in the verb's grammar, the
//     kind and label type fit, the project id and limit are in range.
//  2. The pool's mount point is opened (no symbolic link in it), and the
//     filesystem under it is checked to be the configured one by its UUID
//     (the shared fsident chain: FS_IOC_GETFSUUID; on older kernels the XFS
//     geometry, or for ext4 the statfs fsid, which ext4 derives from the
//     UUID, each only when the statfs magic and the mount table's type
//     agree), and the pool root must be a mount root whose mount table
//     entry shows the filesystem's root, so an unmounted mount point (which
//     the unit's ReadWritePaths= still binds into a mount root) or a bind of
//     a sub-directory is refused.
//  3. The pool's marker is checked: an agent-owned regular file with one
//     link whose pool_uuid is the configured one.
//  4. The target is resolved with openat2 under the pool descriptor
//     (beneath, no symbolic or magic links, no mount crossing; the
//     component walk of fsx when the unit's seccomp filter answers ENOSYS to
//     openat2) as a path-only descriptor, which never blocks; statx then checks its type
//     (so a FIFO or a device is never opened), its device, inode and birth
//     time against the request, its owner (the agent) and, for a file, a
//     single link. Only then is it reopened through the helper's own
//     /proc/self/fd entry, non-blocking and without taking a terminal.
//  5. The verb acts on that descriptor, which is then flushed and closed.
//
// The agent asks while it holds the binding's lock; the helper takes no
// lock of its own.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsident"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsverb"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// resolveBeneath are the openat2 restrictions of every path under a pool.
const resolveBeneath = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV

// markerVersion is the pool marker format the helper reads.
const markerVersion = 1

// refusal is a filesystem verb's closed outcome other than OK.
type refusal struct {
	status pb.Status
	reason string
	err    error
}

// Error implements error.
func (r *refusal) Error() string { return fmt.Sprintf("%s (%s): %v", r.status, r.reason, r.err) }

// Unwrap returns the cause.
func (r *refusal) Unwrap() error { return r.err }

// refuse returns a refusal.
func refuse(s pb.Status, reason string, err error) error {
	return &refusal{status: s, reason: reason, err: err}
}

// isFSVerb reports whether v is a filesystem verb this version serves.
func isFSVerb(v role.Verb) bool {
	return v == role.VerbSetProjectQuota || v == role.VerbClearQuota || v == role.VerbRelabel
}

// fsOpsOf returns the server's filesystem system calls.
func (s *Server) fsOpsOf() *fsOps {
	if s.o.fs != nil {
		return s.o.fs
	}
	return realFSOps()
}

// dispatchFS answers a filesystem verb.
func (s *Server) dispatchFS(x *exchange) (pb.Status, string, *pb.Response) {
	f := &fsRole{cfg: s.o.Config, ops: s.fsOpsOf(), selinux: s.o.SELinuxEnabled}
	var err error
	switch x.verb {
	case role.VerbSetProjectQuota:
		err = f.setQuota(x.req.GetSetQuota())
	case role.VerbClearQuota:
		err = f.clearQuota(x.req.GetClearQuota())
	case role.VerbRelabel:
		err = f.relabel(x.req.GetRelabel())
	}
	// Only a target that passed the grammar and names a configured pool is
	// recorded; a refused one leaves no agent text in the journal.
	x.rec.Target = f.target
	if err == nil {
		return pb.Status_OK, role.ReasonNone, nil
	}
	status, reason := classify(err)
	detail := "request refused before its target was accepted"
	if f.target != "" {
		detail = err.Error()
	}
	s.o.Log.Info("filesystem verb refused", "role", s.o.Role.String(), "verb", x.verb.String(),
		"status", status.String(), "reason", reason, "target", f.target, "error", detail)
	return status, reason, nil
}

// classify maps an error of a filesystem verb to its closed status and
// reason.
func classify(err error) (pb.Status, string) {
	var r *refusal
	switch {
	case errors.As(err, &r):
		return r.status, r.reason
	case errors.Is(err, fsverb.ErrGrammar):
		return pb.Status_BAD_REQUEST, role.ReasonGrammar
	case errors.Is(err, fsverb.ErrRange), errors.Is(err, label.ErrOutOfRange), errors.Is(err, label.ErrInvalid):
		return pb.Status_OUT_OF_RANGE, role.ReasonRange
	case errors.Is(err, fsverb.ErrUnconfigured), errors.Is(err, label.ErrUnconfigured):
		return pb.Status_UNSUPPORTED_HOST, role.ReasonUnconfigured
	case errors.Is(err, unix.EROFS):
		// The pool's mount point is not in the unit's ReadWritePaths=.
		return pb.Status_UNSUPPORTED_HOST, role.ReasonMount
	case errors.Is(err, errIoctlUnsupported), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOSYS),
		errors.Is(err, unix.ESRCH), errors.Is(err, unix.ENOTSUP):
		// No project quota or no label support on this filesystem.
		return pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.EXDEV), errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		// Gone, or not beneath the pool without a link or a mount crossing.
		return pb.Status_TARGET_MISMATCH, role.ReasonTarget
	}
	return pb.Status_INTERNAL, role.ReasonInternal
}

// fsRole serves one filesystem request.
type fsRole struct {
	cfg     *config.Config
	ops     *fsOps
	selinux func() bool
	// target is "<pool>:<path>" once the path passed its verb's grammar
	// and the pool is a configured one; "" before.
	target string
}

// opened is a pool and a target opened and checked for a verb.
type opened struct {
	pool, target int
	// quotaEnforced reports that the pool's mount enforces project quotas
	// (its super options, read from the mount table at open).
	quotaEnforced bool
}

// close closes both descriptors.
func (o *opened) close() {
	for _, fd := range []int{o.target, o.pool} {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
}

// setQuota assigns the project id to a binding directory and sets its hard
// limit; the soft limits and the inode limits are cleared together, so an
// earlier user of the id leaves no limit or grace behind. The limit is set
// before the id is assigned.
func (f *fsRole) setQuota(r *pb.SetProjectQuota) error {
	t := r.GetTarget()
	if err := fsverb.CheckSetQuota(t.GetRel(), t.GetKind()); err != nil {
		return err
	}
	if err := fsverb.CheckProjectID(f.cfg.ProjectIDs, r.GetProjectId()); err != nil {
		return err
	}
	blocks, err := fsverb.QuotaBlocks(f.cfg.ProjectIDs, r.GetHardBytes())
	if err != nil {
		return err
	}
	o, err := f.open(t)
	if err != nil {
		return err
	}
	defer o.close()
	// A limit on a mount that only accounts (or has no project quotas)
	// would bound nothing: refuse it, so the agent never believes a
	// binding is bounded when it is not. The mount options are one signal;
	// they do not follow everything (on ext4, quotaoff -P switches
	// enforcement off while the options still say prjquota; XFS shows
	// pqnoenforce), so the filesystem is also asked for its live quota
	// state (Q_XGETQSTATV), and anything but "project limits enforced",
	// including an error, refuses. Switching quotas off takes host root.
	if !o.quotaEnforced && !guard.Off(guard.HelperFSQuotaEnforced) {
		return refuse(pb.Status_UNSUPPORTED_HOST, role.ReasonQuotaNotEnforced, errors.New("the pool's mount does not enforce project quotas"))
	}
	if !guard.Off(guard.HelperFSQuotaLive) {
		if on, err := f.ops.quotaState(o.pool); err != nil || !on {
			return refuse(pb.Status_UNSUPPORTED_HOST, role.ReasonQuotaNotEnforced,
				errors.Join(errors.New("the filesystem does not enforce project quota limits now"), err))
		}
	}
	cur, err := f.ops.getProject(o.target)
	if err != nil {
		return err
	}
	if cur.Projid != 0 && cur.Projid != r.GetProjectId() && !guard.Off(guard.HelperFSProjectOwner) {
		return refuse(pb.Status_TARGET_MISMATCH, role.ReasonProject, fmt.Errorf("the directory has project id %d", cur.Projid))
	}
	// A grow changes the limit of a published binding and never assigns
	// an id: its existing files would not take it (inheritance applies to
	// new entries only), so the quota would cover almost nothing.
	if fsverb.IsPublishedBinding(t.GetRel()) && cur.Projid != r.GetProjectId() && !guard.Off(guard.HelperFSGrowSameProject) {
		return refuse(pb.Status_TARGET_MISMATCH, role.ReasonProject, errors.New("a published binding without its project id"))
	}
	if err := f.checkNotBelowUsage(o.pool, r.GetProjectId(), blocks); err != nil {
		return err
	}
	if err := f.ops.setQuota(o.pool, diskQuota(r.GetProjectId(), blocks)); err != nil {
		return err
	}
	cur.Projid = r.GetProjectId()
	cur.Xflags |= fsXflagProjinherit
	if err := f.ops.setProject(o.target, cur); err != nil {
		return err
	}
	return f.ops.fsync(o.target)
}

// checkNotBelowUsage refuses a new hard limit of blocks for project id when
// it lowers the current limit (an unlimited id counts as the highest limit)
// below what the id already uses: the VM would fail its writes. Raising a
// limit, or lowering one that still covers the usage, is accepted; only
// CLEAR_PROJECT_QUOTA removes a limit. An id the filesystem has no record
// of uses nothing.
//
// The usage read and the limit write are two calls, not one atomic step: a
// VM writing to the binding between them can leave the id marginally above
// a lowered limit. That is inherent and accepted; the check is a guard
// against lowering a limit far below what is used, not a guarantee (the
// agent's grow path only ever raises a limit).
func (f *fsRole) checkNotBelowUsage(poolFD int, id uint32, blocks uint64) error {
	cur, err := f.ops.getQuota(poolFD, id)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	lowers := cur.BlkHardlimit == 0 || blocks < cur.BlkHardlimit
	if lowers && blocks < cur.Bcount && !guard.Off(guard.HelperFSQuotaBelowUsage) {
		return refuse(pb.Status_OUT_OF_RANGE, role.ReasonBelowUsage,
			fmt.Errorf("a hard limit of %d blocks is below the project's usage of %d blocks", blocks, cur.Bcount))
	}
	return nil
}

// clearQuota removes every limit of the directory's project id: afterwards
// the id is unlimited. It acts only on a directory that carries that id.
// The directory keeps the id; the agent releases the id for reuse only once
// the directory and every file of the id are gone, so that a new binding
// never inherits their usage.
func (f *fsRole) clearQuota(r *pb.ClearProjectQuota) error {
	t := r.GetTarget()
	if err := fsverb.CheckClearQuota(t.GetRel(), t.GetKind()); err != nil {
		return err
	}
	if err := fsverb.CheckProjectID(f.cfg.ProjectIDs, r.GetProjectId()); err != nil {
		return err
	}
	o, err := f.open(t)
	if err != nil {
		return err
	}
	defer o.close()
	cur, err := f.ops.getProject(o.target)
	if err != nil {
		return err
	}
	if cur.Projid != r.GetProjectId() && !guard.Off(guard.HelperFSProjectOwner) {
		return refuse(pb.Status_TARGET_MISMATCH, role.ReasonProject, fmt.Errorf("the directory has project id %d", cur.Projid))
	}
	if err := f.ops.setQuota(o.pool, diskQuota(r.GetProjectId(), 0)); err != nil {
		return err
	}
	return f.ops.fsync(o.target)
}

// diskQuota is the Q_XSETQLIM request for project id with a hard block
// limit (0: unlimited) and no soft or inode limits.
func diskQuota(id uint32, blocks uint64) *fsDiskQuota {
	q := &fsDiskQuota{Version: fsDquotVersion, Flags: fsProjQuota, ID: id, BlkHardlimit: blocks, Fieldmask: fsDqAllLimits}
	if guard.Off(guard.HelperFSQuotaAllLimits) {
		q.Fieldmask = fsDqBHard
	}
	return q
}

// relabel sets the label of a staged VM file or binding directory, built
// by the helper from its own label map and the request's type and
// categories, and reads it back.
func (f *fsRole) relabel(r *pb.Relabel) error {
	t := r.GetTarget()
	if r.GetC1() > label.MaxCategory || r.GetC2() > label.MaxCategory {
		return fmt.Errorf("%w: category above %d", fsverb.ErrRange, label.MaxCategory)
	}
	k := label.Key{Type: labelType(r.GetType()), C1: uint16(r.GetC1()), C2: uint16(r.GetC2())} // #nosec G115 -- checked above
	if err := fsverb.CheckRelabel(t.GetRel(), t.GetKind(), k.Type); err != nil {
		return err
	}
	m := fsverb.LabelMap(f.cfg.SELinux)
	want, err := k.Render(m)
	if err != nil {
		return err
	}
	if !f.selinux() && !guard.Off(guard.HelperFSSELinuxRequired) {
		// Without SELinux the attribute would be stored and mean nothing.
		return refuse(pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, errors.New("SELinux is not enabled"))
	}
	o, err := f.open(t)
	if err != nil {
		return err
	}
	defer o.close()
	if err := f.ops.setLabel(o.target, append([]byte(want), 0)); err != nil {
		return err
	}
	got, err := f.ops.getLabel(o.target)
	if err != nil {
		return err
	}
	if err := k.Match(m, string(got)); err != nil && !guard.Off(guard.HelperFSLabelReadback) {
		return refuse(pb.Status_INTERNAL, role.ReasonLabelReadback, err)
	}
	return f.ops.fsync(o.target)
}

// labelType maps the wire label type.
func labelType(t pb.LabelType) label.Type {
	switch t {
	case pb.LabelType_LABEL_TYPE_VM_IMAGE:
		return label.TypeVMImage
	case pb.LabelType_LABEL_TYPE_VM_DIR:
		return label.TypeVMDir
	}
	return label.TypeUnspecified
}

// open opens and checks the pool and the target of a request.
func (f *fsRole) open(t *pb.Target) (*opened, error) {
	pool, err := fsverb.FindPool(f.cfg, t.GetPool())
	if err != nil {
		return nil, err
	}
	// Every verb checked the path against its grammar before opening.
	f.target = pool.Name + ":" + t.GetRel()
	_, markerID, err := fsverb.PoolIdentity(pool)
	if err != nil {
		return nil, err
	}
	o := &opened{pool: -1, target: -1}
	if o.pool, err = f.ops.openPool(pool.Mount); err != nil {
		// A missing mount point or a link in its path is the host's
		// configuration, not the agent's request.
		return nil, refuse(pb.Status_UNSUPPORTED_HOST, role.ReasonMount, err)
	}
	ok := false
	defer func() {
		if !ok {
			o.close()
		}
	}()
	fsType, superOpts, err := f.checkFilesystemRoot(o.pool)
	if err != nil {
		return nil, err
	}
	o.quotaEnforced = quotaEnforced(superOpts)
	if err := f.checkFSUUID(o.pool, fsType, pool.FSUUID); err != nil {
		return nil, err
	}
	if err := f.checkMarker(o.pool, markerID); err != nil {
		return nil, err
	}
	if o.target, err = f.openTarget(o.pool, t); err != nil {
		return nil, err
	}
	ok = true
	return o, nil
}

// poolMismatch is the refusal of a pool that is not the configured one.
func poolMismatch(format string, args ...any) error {
	return refuse(pb.Status_TARGET_MISMATCH, role.ReasonPoolIdentity, fmt.Errorf(format, args...))
}

// checkFilesystemRoot checks that the pool root is the root of a mount
// whose root is the root of its filesystem (the mountinfo root field is
// "/"), and returns that mount's filesystem type from the mount table. The
// unit's ReadWritePaths= binds the pool path onto itself, which makes it a
// mount root in any case; the bind of a mounted pool still has the
// filesystem root as its root, while the bind of an unmounted mount point
// or of a sub-directory of some filesystem does not.
func (f *fsRole) checkFilesystemRoot(poolFD int) (fsType, superOpts string, err error) {
	id, isRoot, err := f.ops.mountOf(poolFD)
	if err != nil {
		return "", "", err
	}
	off := guard.Off(guard.HelperFSPoolFilesystemRoot)
	if !isRoot && !off {
		return "", "", poolMismatch("the pool is not the root of a mount")
	}
	info, err := f.ops.mountinfo()
	if err != nil {
		return "", "", fmt.Errorf("read the mount table: %w", err)
	}
	root, e, ok := mountByID(info, id)
	if !ok {
		return "", "", poolMismatch("the pool's mount %d is not in the mount table", id)
	}
	if root != "/" && !off {
		return "", "", poolMismatch("the pool's mount shows %q of its filesystem, not its root", root)
	}
	return e.fsType, e.superOpts, nil
}

// mountByID returns the root field and the entry of mount id in a
// mountinfo table.
func mountByID(info []byte, id uint64) (root string, e mountEntry, ok bool) {
	want := strconv.FormatUint(id, 10)
	for _, line := range strings.Split(string(info), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != want {
			continue
		}
		e, err := parseMountLine(line)
		if err != nil {
			return "", mountEntry{}, false
		}
		return fields[3], e, true
	}
	return "", mountEntry{}, false
}

// quotaEnforced reports whether a mount's super options enforce project
// quotas: prjquota (or its aliases) and not pqnoenforce, which only
// accounts.
func quotaEnforced(superOpts string) bool {
	on := false
	for _, o := range strings.Split(superOpts, ",") {
		switch o {
		case "pqnoenforce":
			return false
		case "prjquota", "pquota", "prjjquota":
			on = true
		}
	}
	return on
}

// checkFSUUID checks that the filesystem of the pool root, of mount table
// type fsType, carries the UUID want, by the identity chain every helper
// role shares (fsident): FS_IOC_GETFSUUID; otherwise the XFS geometry's
// UUID on XFS, or the statfs fsid ext4 derives from its UUID on ext4. Any
// other filesystem without the ioctl cannot be identified and is refused.
func (f *fsRole) checkFSUUID(poolFD int, fsType, want string) error {
	_, err := fsident.Verify(poolFD, fsType, want, f.ops.ident)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fsident.ErrMismatch):
		if guard.Off(guard.HelperFSPoolFSUUID) {
			return nil
		}
		return poolMismatch("%v", err)
	case errors.Is(err, fsident.ErrUnsupported):
		return refuse(pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, err)
	}
	return err
}

// checkMarker checks the pool marker: an agent-owned regular file with one
// link, whose pool_uuid is want.
func (f *fsRole) checkMarker(poolFD int, want [16]byte) error {
	fd, st, err := f.openPath(poolFD, fsverb.MarkerName)
	if err != nil {
		if guard.Off(guard.HelperFSPoolMarker) {
			return nil
		}
		return poolMismatch("open the pool marker: %v", err)
	}
	defer func() { _ = unix.Close(fd) }()
	if !guard.Off(guard.HelperFSPoolMarker) {
		switch {
		case st.Mode&unix.S_IFMT != unix.S_IFREG:
			return poolMismatch("the pool marker is not a regular file")
		case st.Uid != f.cfg.Agent.UID:
			return poolMismatch("the pool marker is owned by uid %d", st.Uid)
		case st.Nlink != 1:
			return poolMismatch("the pool marker has %d links", st.Nlink)
		case st.Size > fsverb.MaxMarker:
			return poolMismatch("the pool marker has %d bytes", st.Size)
		}
	}
	rfd, err := f.reopen(fd, st, false)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(rfd) }()
	buf := make([]byte, fsverb.MaxMarker+1)
	n, err := readFull(f.ops.read, rfd, buf)
	if err != nil {
		return fmt.Errorf("read the pool marker: %w", err)
	}
	var m struct {
		V        int    `json:"v"`
		PoolUUID string `json:"pool_uuid"`
	}
	if guard.Off(guard.HelperFSPoolMarker) {
		return nil
	}
	if n > fsverb.MaxMarker || json.Unmarshal(buf[:n], &m) != nil || m.V != markerVersion || len(m.PoolUUID) != 32 {
		return poolMismatch("the pool marker does not decode")
	}
	got, err := fsverb.ParseUUID(m.PoolUUID)
	if err != nil || got != want {
		return poolMismatch("the pool marker's pool_uuid is not the configured one")
	}
	return nil
}

// readFull reads until buf is full or end of file.
func readFull(read func(int, []byte) (int, error), fd int, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := read(fd, buf[n:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return n, err
		}
		if m == 0 {
			break
		}
		n += m
	}
	return n, nil
}

// openPath resolves rel beneath poolFD as a path-only descriptor (it never
// blocks, whatever the inode) and reads its status with the birth time.
func (f *fsRole) openPath(poolFD int, rel string) (int, *unix.Statx_t, error) {
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC, Resolve: resolveBeneath}
	fd, err := f.ops.openat2(poolFD, rel, &how)
	if err != nil {
		return -1, nil, fmt.Errorf("resolve %q: %w", rel, err)
	}
	var st unix.Statx_t
	if err := f.ops.statx(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, nil, fmt.Errorf("statx %q: %w", rel, err)
	}
	return fd, &st, nil
}

// openTarget resolves and checks the target, then reopens it for the verb.
func (f *fsRole) openTarget(poolFD int, t *pb.Target) (int, error) {
	fd, st, err := f.openPath(poolFD, t.GetRel())
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := f.checkTarget(t, st); err != nil {
		return -1, err
	}
	return f.reopen(fd, st, t.GetKind() == fsverb.KindDir)
}

// targetMismatch is the refusal of a target that is not the request's.
func targetMismatch(format string, args ...any) error {
	return refuse(pb.Status_TARGET_MISMATCH, role.ReasonTarget, fmt.Errorf(format, args...))
}

// checkTarget checks a target's status against the request: type first
// (nothing but a directory or a regular file is ever opened), then device,
// inode and birth time, owner and, for a file, the link count.
func (f *fsRole) checkTarget(t *pb.Target, st *unix.Statx_t) error {
	want := uint16(unix.S_IFREG)
	if t.GetKind() == fsverb.KindDir {
		want = unix.S_IFDIR
	}
	if st.Mode&unix.S_IFMT != want && !guard.Off(guard.HelperFSTargetType) {
		return targetMismatch("type %#o, want %#o", st.Mode&unix.S_IFMT, want)
	}
	if st.Mask&unix.STATX_BTIME == 0 {
		return refuse(pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, errors.New("no birth time"))
	}
	btime, ok := btimeNS(st.Btime)
	if !guard.Off(guard.HelperFSTargetIdentity) &&
		(unix.Mkdev(st.Dev_major, st.Dev_minor) != t.GetDev() || st.Ino != t.GetIno() || !ok || btime != t.GetBtimeNs()) {
		return targetMismatch("device, inode or birth time differ")
	}
	if st.Uid != f.cfg.Agent.UID && !guard.Off(guard.HelperFSTargetOwner) {
		return targetMismatch("owned by uid %d", st.Uid)
	}
	if t.GetKind() == fsverb.KindFile && st.Nlink != 1 && !guard.Off(guard.HelperFSTargetNlink) {
		return targetMismatch("%d links", st.Nlink)
	}
	return nil
}

// btimeNS is a birth time in nanoseconds since the epoch; false when it
// does not fit.
func btimeNS(ts unix.StatxTimestamp) (int64, bool) {
	const nsPerSec = 1_000_000_000
	if ts.Sec > (1<<63-1)/nsPerSec-1 || ts.Sec < -(1<<63)/nsPerSec+1 {
		return 0, false
	}
	return ts.Sec*nsPerSec + int64(ts.Nsec), true
}

// reopen opens the checked path-only descriptor fd for reading through
// the helper's own /proc/self/fd entry, non-blocking and without taking a
// controlling terminal, and checks it is still the same inode.
func (f *fsRole) reopen(fd int, st *unix.Statx_t, dir bool) (int, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOCTTY
	if guard.Off(guard.HelperFSReopenNonblock) {
		flags = unix.O_RDONLY | unix.O_CLOEXEC
	}
	if dir {
		flags |= unix.O_DIRECTORY
	}
	rfd, err := f.ops.reopen(fd, flags)
	if err != nil {
		return -1, fmt.Errorf("reopen: %w", err)
	}
	var rst unix.Stat_t
	if err := f.ops.fstat(rfd, &rst); err != nil {
		_ = unix.Close(rfd)
		return -1, fmt.Errorf("fstat the reopened target: %w", err)
	}
	if rst.Ino != st.Ino || rst.Dev != unix.Mkdev(st.Dev_major, st.Dev_minor) {
		_ = unix.Close(rfd)
		return -1, targetMismatch("the reopened descriptor is another inode")
	}
	return rfd, nil
}
