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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// recorder collects trace events.
type recorder struct {
	mu sync.Mutex
	ev []Event
}

func (r *recorder) add(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ev = append(r.ev, e)
}

func (r *recorder) ops() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.ev))
	for i, e := range r.ev {
		out[i] = e.Op
	}
	return out
}

func (r *recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ev = nil
}

func indexOf(ops []string, op string, from int) int {
	for i := from; i < len(ops); i++ {
		if ops[i] == op {
			return i
		}
	}
	return -1
}

// newRoot opens a fresh pool-root stand-in on the runner's filesystem.
func newRoot(t *testing.T) (*Root, *recorder, string) {
	t.Helper()
	dir := t.TempDir()
	rec := &recorder{}
	r, err := OpenRoot(dir, Options{Trace: rec.add})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	return r, rec, dir
}

// skipUnsupported skips the test with the reason when err says the runner's
// filesystem lacks the feature; those features are covered in the testbed.
func skipUnsupported(t *testing.T, feature string, err error) {
	t.Helper()
	if err != nil && (errors.Is(err, ErrUnsupported) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP)) {
		t.Skipf("%s is not available on the runner filesystem (%v); covered by the testbed run", feature, err)
	}
}

func TestOpenat2RefusesSymlinksDotDotAndEscapes(t *testing.T) {
	r, _, dir := newRoot(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plain"), []byte("x"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o700))
	require.NoError(t, os.Symlink("plain", filepath.Join(dir, "link")))
	require.NoError(t, os.Symlink("sub", filepath.Join(dir, "dirlink")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "inner"), []byte("y"), 0o600))
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "out")))

	f, err := r.OpenFile("plain", unix.O_RDONLY)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	f, err = r.OpenFile("sub/inner", unix.O_RDONLY)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	tests := []struct {
		name string
		rel  string
	}{
		{"final symlink", "link"},
		{"symlinked directory component", "dirlink/inner"},
		{"symlink out of the root", "out/secret"},
		{"dot-dot", "sub/../plain"},
		{"leading dot-dot", "../x"},
		{"absolute", filepath.Join(dir, "plain")},
		{"empty", ""},
		{"NUL", "pl\x00ain"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := r.OpenFile(tt.rel, unix.O_RDONLY)
			if f != nil {
				_ = f.Close()
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrEscape)
		})
	}
}

func TestOpenat2RefusesMagicLinks(t *testing.T) {
	// /proc/<pid> holds fd/N magic links; the root and the link share one
	// mount, so only the magic-link rule can refuse the open.
	r, err := OpenRoot(fmt.Sprintf("/proc/%d", os.Getpid()), Options{})
	if err != nil {
		t.Skipf("cannot open /proc/%d as a root: %v", os.Getpid(), err)
	}
	defer func() { _ = r.Close() }()
	f, err := r.OpenFile("fd/0", unix.O_RDONLY)
	if f != nil {
		_ = f.Close()
	}
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEscape)
	assert.ErrorIs(t, err, unix.ELOOP)
}

func TestOpenat2RefusesMountCrossing(t *testing.T) {
	st := unix.Stat_t{}
	var proc unix.Stat_t
	require.NoError(t, unix.Stat("/", &st))
	if err := unix.Stat("/proc", &proc); err != nil || proc.Dev == st.Dev {
		t.Skip("/proc is not a separate mount here")
	}
	r, err := OpenRoot("/", Options{})
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	f, err := r.OpenDir("proc")
	if f != nil {
		_ = f.Close()
	}
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEscape)
	assert.ErrorIs(t, err, unix.EXDEV)
}

func TestOpenRootRefusesSymlinkedRoot(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink(dir, dir+"-link"))
	t.Cleanup(func() { _ = os.Remove(dir + "-link") })
	_, err := OpenRoot(dir+"-link", Options{})
	require.Error(t, err)
}

func TestOpenat2ENOSYSIsRefusedWithoutFallback(t *testing.T) {
	enosys := func(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }

	t.Run("at open", func(t *testing.T) {
		rec := &recorder{}
		sys := realSyscalls()
		sys.openat2 = enosys
		_, err := openRoot(t.TempDir(), Options{Trace: rec.add}, sys)
		require.ErrorIs(t, err, ErrNoOpenat2)
		assert.ErrorIs(t, err, ErrUnsupported)
		for _, op := range rec.ops() {
			assert.Equal(t, "openat2", op, "no other lookup may be attempted")
		}
	})

	t.Run("later", func(t *testing.T) {
		r, rec, dir := newRoot(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), nil, 0o600))
		r.sys.openat2 = enosys
		rec.reset()
		_, err := r.OpenFile("f", unix.O_RDONLY)
		require.ErrorIs(t, err, ErrNoOpenat2)
		_, err = r.CreateFile("g", 0o600)
		require.ErrorIs(t, err, ErrNoOpenat2)
		_, statErr := os.Stat(filepath.Join(dir, "g"))
		assert.True(t, errors.Is(statErr, fs.ErrNotExist), "nothing was created by a fallback path")
		assert.Equal(t, []string{"openat2", "openat2"}, rec.ops())
	})
}

func TestCreateFileModelAOrder(t *testing.T) {
	r, rec, dir := newRoot(t)
	const vmuid = 54321
	rec.reset()

	f, err := r.CreateFile("disk.raw", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	acl := ModelAFileACL(vmuid, PermR|PermW)
	err = f.ApplyACL(acl)
	skipUnsupported(t, "POSIX ACLs", err)
	require.NoError(t, err)

	ops := rec.ops()
	fchmod := indexOf(ops, "fchmod", 0)
	setx := indexOf(ops, "fsetxattr", 0)
	require.GreaterOrEqual(t, fchmod, 0)
	require.GreaterOrEqual(t, setx, 0)
	assert.Less(t, fchmod, setx, "fchmod must come before the ACL")
	assert.Equal(t, -1, indexOf(ops, "fchmod", setx), "no fchmod after the ACL")

	// The group bits of st_mode are now the mask; verification does not look.
	st, err := f.Stat()
	require.NoError(t, err)
	assert.Equal(t, uint32(0o660), st.Perm())
	require.NoError(t, f.VerifyACL(acl))

	// A later fchmod is refused and never reaches the kernel.
	rec.reset()
	err = f.Chmod(0o600)
	require.ErrorIs(t, err, ErrChmodAfterACL)
	assert.Equal(t, -1, indexOf(rec.ops(), "fchmod", 0))

	// The same holds for a fresh handle: the probe finds the ACL.
	g, err := r.OpenFile("disk.raw", unix.O_RDWR)
	require.NoError(t, err)
	defer func() { _ = g.Close() }()
	rec.reset()
	require.ErrorIs(t, g.Chmod(0o600), ErrChmodAfterACL)
	assert.Equal(t, -1, indexOf(rec.ops(), "fchmod", 0))

	disk, err := os.Stat(filepath.Join(dir, "disk.raw"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o660), disk.Mode().Perm())
}

func TestApplyACLRequiresBaseModeFirst(t *testing.T) {
	r, _, dir := newRoot(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pre"), nil, 0o600))
	f, err := r.OpenFile("pre", unix.O_RDWR)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	err = f.ApplyACL(ModelAFileACL(1, PermR))
	require.ErrorIs(t, err, ErrACLBeforeChmod)

	err = f.ApplyACL(ACL{{Tag: TagUserObj, Perm: 6}})
	require.ErrorIs(t, err, ErrACLMalformed)
}

func TestVerifyACLIsExact(t *testing.T) {
	r, _, _ := newRoot(t)
	const vmuid = 4000
	want := ModelAFileACL(vmuid, PermR|PermW)

	f, err := r.CreateFile("d", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	// No extended ACL at all.
	err = f.VerifyACL(want)
	require.ErrorIs(t, err, ErrACLMismatch)

	err = f.ApplyACL(want)
	skipUnsupported(t, "POSIX ACLs", err)
	require.NoError(t, err)
	require.NoError(t, f.VerifyACL(want))

	set := func(acl ACL) {
		t.Helper()
		rawSetXattr(t, f, XattrACLAccess, EncodeACL(acl))
	}
	tests := []struct {
		name string
		acl  ACL
	}{
		{"wrong uid", ModelAFileACL(vmuid+1, PermR|PermW)},
		{"wrong perm and mask", ModelAFileACL(vmuid, PermR)},
		{"wrong mask only", ACL{
			{Tag: TagUserObj, Perm: PermR | PermW}, {Tag: TagUser, Perm: PermR | PermW, ID: vmuid},
			{Tag: TagGroupObj}, {Tag: TagMask, Perm: PermR}, {Tag: TagOther},
		}},
		{"extra named user", append(ModelAFileACL(vmuid, PermR|PermW), ACLEntry{Tag: TagUser, Perm: PermR, ID: vmuid + 2})},
		{"extra group entry", append(ModelAFileACL(vmuid, PermR|PermW), ACLEntry{Tag: TagGroup, Perm: PermR, ID: 77})},
		{"group_obj grants", ACL{
			{Tag: TagUserObj, Perm: PermR | PermW}, {Tag: TagUser, Perm: PermR | PermW, ID: vmuid},
			{Tag: TagGroupObj, Perm: PermR}, {Tag: TagMask, Perm: PermR | PermW}, {Tag: TagOther},
		}},
		{"other grants", ACL{
			{Tag: TagUserObj, Perm: PermR | PermW}, {Tag: TagUser, Perm: PermR | PermW, ID: vmuid},
			{Tag: TagGroupObj}, {Tag: TagMask, Perm: PermR | PermW}, {Tag: TagOther, Perm: PermR},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set(tt.acl)
			err := f.VerifyACL(want)
			require.ErrorIs(t, err, ErrACLMismatch)
		})
	}

	t.Run("restored", func(t *testing.T) {
		set(want)
		require.NoError(t, f.VerifyACL(want))
	})
}

func TestDefaultACLIsRefused(t *testing.T) {
	r, _, dir := newRoot(t)
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.RefuseDefaultACL(), "a plain directory passes")

	d, err := root.Mkdir("bind", 0o700)
	require.NoError(t, err)
	defer func() { _ = d.Close() }()
	const vmuid = 4001
	want := ModelADirACL(vmuid)
	err = d.ApplyACL(want)
	skipUnsupported(t, "POSIX ACLs", err)
	require.NoError(t, err)
	require.NoError(t, d.VerifyACL(want))

	def := ACL{{Tag: TagUserObj, Perm: 7}, {Tag: TagGroupObj, Perm: 5}, {Tag: TagOther, Perm: 5}}
	rawSetXattr(t, d, XattrACLDefault, EncodeACL(def))
	require.ErrorIs(t, d.RefuseDefaultACL(), ErrDefaultACL)
	require.ErrorIs(t, d.VerifyACL(want), ErrDefaultACL)

	// A new file below inherits the default ACL: the pool must never get here.
	require.DirExists(t, filepath.Join(dir, "bind"))
}

func TestStatxRequiresBirthTime(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("b", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	st, err := f.Statx()
	if errors.Is(err, ErrNoBtime) {
		t.Skipf("statx reports no birth time on the runner filesystem; covered by the testbed run")
	}
	require.NoError(t, err)
	assert.False(t, st.Btime.IsZero())
	assert.WithinDuration(t, time.Now(), st.Btime, time.Minute)
	assert.True(t, st.IsRegular())
	assert.Equal(t, uint32(1), st.Nlink)
	assert.Equal(t, uint32(os.Geteuid()), st.UID)
}

func TestXattrRoundTrip(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("x", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	_, err = f.GetXattr("user.vrtg.stamp")
	require.ErrorIs(t, err, ErrNoAttr)

	err = f.SetXattr("user.vrtg.stamp", []byte("stamp-1"))
	skipUnsupported(t, "user xattrs", err)
	require.NoError(t, err)
	got, err := f.GetXattr("user.vrtg.stamp")
	require.NoError(t, err)
	assert.Equal(t, "stamp-1", string(got))

	big := bytes.Repeat([]byte{'a'}, 1500)
	require.NoError(t, f.SetXattr("user.vrtg.big", big))
	got, err = f.GetXattr("user.vrtg.big")
	require.NoError(t, err)
	assert.Equal(t, big, got)
}

func TestLabelHooks(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("l", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	k := label.Key{Type: label.TypeVMImage, C1: 1, C2: 2}
	m := label.Map{User: "system_u", Role: "object_r", Sensitivity: "s0", VMImage: "vrtg_vm_image_t", VMDir: "vrtg_vm_dir_t", CatMax: 1023}
	var lb Labeler = NopLabeler{}
	require.NoError(t, lb.Apply(context.Background(), f, Location{Pool: "p", Rel: "l"}, k))
	require.NoError(t, lb.Verify(f, k))

	if _, err := f.Label(); err == nil {
		t.Skip("the runner has SELinux labels; the labelled paths run in the enforcing testbed guest")
	} else {
		assert.ErrorIs(t, err, ErrNoLabel)
	}
	lb = XattrLabeler{Map: m}
	err = lb.Apply(context.Background(), f, Location{Pool: "p", Rel: "l"}, k)
	require.Error(t, err, "an unprivileged process cannot set a security label on this host")
	require.ErrorIs(t, lb.Verify(f, k), ErrNoLabel)
	require.Error(t, XattrLabeler{}.Apply(context.Background(), f, Location{}, k), "an unconfigured map renders no label")
}

func TestFsyncFaultLatchIsSticky(t *testing.T) {
	r, rec, _ := newRoot(t)
	var calls atomic.Int32
	r.sys.fsync = func(fd int) error {
		if calls.Add(1) == 2 {
			return unix.EIO
		}
		return unix.Fsync(fd)
	}
	a, err := r.CreateFile("a", 0o600)
	require.NoError(t, err)
	defer func() { _ = a.Close() }()
	b, err := r.CreateFile("b", 0o600)
	require.NoError(t, err)
	defer func() { _ = b.Close() }()
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	require.NoError(t, a.Sync(), "first fsync succeeds")
	err = a.Sync()
	require.ErrorIs(t, err, ErrFaulted, "an injected EIO latches")
	require.ErrorIs(t, err, unix.EIO)
	require.NotNil(t, r.Latch().Fault())
	assert.Equal(t, "fsync", r.Latch().Fault().Op)

	n := calls.Load()
	rec.reset()
	for name, fn := range map[string]func() error{
		"same fd":      a.Sync,
		"other fd":     b.Sync,
		"directory":    root.Sync,
		"fdatasync":    a.Datasync,
		"prealloc":     func() error { _, e := PreallocateMarker(root, "m.part", 4096); return e },
		"rename+fsync": func() error { return RenameDurable(root, "a", root, "a2", RenameNoReplace) },
	} {
		err := fn()
		require.ErrorIs(t, err, ErrFaulted, name)
	}
	assert.Equal(t, n, calls.Load(), "the fd is never fsynced again once latched")
	assert.Equal(t, -1, indexOf(rec.ops(), "fsync", 0))
	assert.Equal(t, -1, indexOf(rec.ops(), "renameat2", 0), "a durable rename is not even started")
	assert.FileExists(t, filepath.Join(r.path, "a"))
}

func TestFdatasyncAndDirFaultLatch(t *testing.T) {
	r, _, _ := newRoot(t)
	r.sys.fdatasync = func(int) error { return unix.EIO }
	f, err := r.CreateFile("f", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	require.ErrorIs(t, f.Datasync(), ErrFaulted)
	require.Equal(t, "fdatasync", r.Latch().Fault().Op)
}

func TestRenameDurable(t *testing.T) {
	r, _, dir := newRoot(t)
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	sub, err := root.Mkdir("sub", 0o700)
	require.NoError(t, err)
	defer func() { _ = sub.Close() }()

	f, err := root.CreateFile("src", 0o600)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	other, err := root.CreateFile("other", 0o600)
	require.NoError(t, err)
	require.NoError(t, other.Close())

	require.NoError(t, RenameDurable(root, "src", sub, "dst", RenameNoReplace))
	assert.FileExists(t, filepath.Join(dir, "sub", "dst"))
	assert.NoFileExists(t, filepath.Join(dir, "src"))

	err = RenameDurable(root, "other", sub, "dst", RenameNoReplace)
	require.Error(t, err)
	assert.ErrorIs(t, err, fs.ErrExist, "an existing target is refused, never overwritten")
	assert.FileExists(t, filepath.Join(dir, "other"))

	require.NoError(t, RenameDurable(root, "other", sub, "dst", RenameReplace))
	assert.NoFileExists(t, filepath.Join(dir, "other"))

	for _, bad := range []string{"", "a/b", "..", "."} {
		require.ErrorIs(t, Rename(root, bad, sub, "x", RenameNoReplace), ErrName, bad)
	}
}

func TestRenameDurableReportsRenameWithoutDurability(t *testing.T) {
	r, _, dir := newRoot(t)
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	f, err := root.CreateFile("src", 0o600)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	r.sys.fsync = func(int) error { return unix.EIO }
	err = RenameDurable(root, "src", root, "dst", RenameNoReplace)
	var nd *NotDurableError
	require.ErrorAs(t, err, &nd)
	require.ErrorIs(t, err, ErrFaulted)
	assert.FileExists(t, filepath.Join(dir, "dst"), "the rename itself took effect")
}

func TestCloneMapsUnsupported(t *testing.T) {
	r, _, _ := newRoot(t)
	src, err := r.CreateFile("src", 0o600)
	require.NoError(t, err)
	defer func() { _ = src.Close() }()
	payload := bytes.Repeat([]byte("clone-me"), 1024)
	_, err = src.WriteAt(payload, 0)
	require.NoError(t, err)
	require.NoError(t, src.Sync())
	dst, err := r.CreateFile("dst", 0o600)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	err = Clone(dst, src)
	if err != nil {
		require.ErrorIs(t, err, ErrCloneUnsupported)
		t.Logf("FICLONE not supported on the runner filesystem (%v); reflink content check is covered by the testbed run", err)
		return
	}
	got := make([]byte, len(payload))
	_, err = dst.ReadAt(got, 0)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
}

func TestCopySparsePreservesHoles(t *testing.T) {
	r, _, _ := newRoot(t)
	src, err := r.CreateFile("src", 0o600)
	require.NoError(t, err)
	defer func() { _ = src.Close() }()
	const size = 16 << 20
	require.NoError(t, src.Truncate(size))
	head := bytes.Repeat([]byte{0xAB}, 5000)
	mid := bytes.Repeat([]byte{0xCD}, 70000)
	_, err = src.WriteAt(head, 0)
	require.NoError(t, err)
	_, err = src.WriteAt(mid, 9<<20)
	require.NoError(t, err)
	require.NoError(t, src.Sync())
	sst, err := src.Stat()
	require.NoError(t, err)

	dst, err := r.CreateFile("dst", 0o600)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()
	n, err := CopySparse(context.Background(), dst, src)
	require.NoError(t, err)
	assert.Greater(t, n, int64(0))

	dstat, err := dst.Stat()
	require.NoError(t, err)
	assert.Equal(t, int64(size), dstat.Size, "size follows the source, including a trailing hole")
	got := make([]byte, 70000)
	_, err = dst.ReadAt(got, 9<<20)
	require.NoError(t, err)
	assert.Equal(t, mid, got)
	gh := make([]byte, 5000)
	_, err = dst.ReadAt(gh, 0)
	require.NoError(t, err)
	assert.Equal(t, head, gh)
	zero := make([]byte, 4096)
	_, err = dst.ReadAt(zero, 12<<20)
	require.NoError(t, err)
	assert.Equal(t, make([]byte, 4096), zero)
	if sst.Blocks*512 < size/2 {
		assert.Less(t, dstat.Blocks*512, int64(size/2), "holes stay holes")
	} else {
		t.Log("the runner filesystem does not keep holes; sparseness not asserted")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dst2, err := r.CreateFile("dst2", 0o600)
	require.NoError(t, err)
	defer func() { _ = dst2.Close() }()
	_, err = CopySparse(ctx, dst2, src)
	require.ErrorIs(t, err, context.Canceled)
}

func TestMarkerPreallocatedWrite(t *testing.T) {
	r, rec, dir := newRoot(t)
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	part, err := PreallocateMarker(root, ".vrtg-pool.part", 4096)
	if err != nil {
		skipUnsupported(t, "fallocate", err)
		require.NoError(t, err)
	}
	defer func() { _ = part.Close() }()
	st, err := part.Stat()
	require.NoError(t, err)
	assert.Equal(t, int64(0), st.Size, "the reservation does not change the apparent size")
	assert.Equal(t, uint32(0o600), st.Perm())
	if st.Blocks == 0 {
		t.Log("the runner filesystem reports no blocks for the reservation")
	}

	rec.reset()
	body := []byte(`{"v":1}`)
	require.NoError(t, part.WritePrealloc(body))
	ops := rec.ops()
	assert.Equal(t, -1, indexOf(ops, "fallocate", 0), "writing the marker allocates nothing")
	assert.Less(t, indexOf(ops, "pwrite", 0), indexOf(ops, "fsync", 0))

	require.NoError(t, RenameDurable(root, ".vrtg-pool.part", root, ".vrtg-pool", RenameNoReplace))
	got, err := os.ReadFile(filepath.Join(dir, ".vrtg-pool"))
	require.NoError(t, err)
	assert.Equal(t, body, got)

	require.ErrorIs(t, part.WritePrealloc(make([]byte, 4097)), ErrNotPreallocated)
	plain, err := root.CreateFile("plain", 0o600)
	require.NoError(t, err)
	defer func() { _ = plain.Close() }()
	require.ErrorIs(t, plain.WritePrealloc(body), ErrNotPreallocated)

	_, err = PreallocateMarker(root, ".vrtg-pool", 4096)
	require.ErrorIs(t, err, fs.ErrExist, "an existing marker is never reused")
}

func TestVerifyAndMutateUseTheFd(t *testing.T) {
	r, rec, _ := newRoot(t)
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	rec.reset()

	f, err := root.CreateFile("disk", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	_, err = f.Statx()
	if err != nil && !errors.Is(err, ErrNoBtime) {
		require.NoError(t, err)
	}
	require.NoError(t, f.Truncate(1<<20))
	require.NoError(t, f.Sync())
	_ = f.SetXattr("user.vrtg.stamp", []byte("s"))
	_, _ = f.GetXattr("user.vrtg.stamp")
	require.NoError(t, f.Pin())
	_, err = f.Probe()
	require.NoError(t, err)
	require.NoError(t, f.Unpin())

	// Inode mutations and checks are fd operations and carry no path; only
	// entry operations (lookup, create, rename, unlink) name an entry.
	entry := map[string]bool{"openat2": true, "mkdirat": true, "renameat2": true, "unlinkat": true}
	allowed := map[string]bool{
		"fstat": true, "statx": true, "fgetxattr": true, "fsetxattr": true, "fchmod": true,
		"ftruncate": true, "fsync": true, "fdatasync": true, "pwrite": true, "fallocate": true,
		"fcntl-ofd-setlk": true, "fcntl-ofd-getlk": true, "fcntl-ofd-setlkw": true, "ficlone": true,
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, e := range rec.ev {
		switch {
		case entry[e.Op]:
			assert.NotEmpty(t, e.Rel, e.Op)
		case allowed[e.Op]:
			assert.Empty(t, e.Rel, "%s must be an fd operation", e.Op)
		default:
			t.Errorf("unexpected operation %q: a path-based mutation or an unlisted call", e.Op)
		}
	}
}

func TestClosedHandleRefuses(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("c", 0o600)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, f.Close(), "close is idempotent")
	_, err = f.Stat()
	require.ErrorIs(t, err, ErrClosed)
	require.ErrorIs(t, f.Sync(), ErrClosed)
	require.ErrorIs(t, f.Pin(), ErrClosed)
}

func TestCreateFileIsExclusive(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("e", 0o640)
	require.NoError(t, err)
	st, err := f.Stat()
	require.NoError(t, err)
	assert.Equal(t, uint32(0o640), st.Perm())
	require.NoError(t, f.Close())
	_, err = r.CreateFile("e", 0o600)
	require.ErrorIs(t, err, fs.ErrExist)
	for _, bad := range []string{"a/b", "..", "", "x\x00"} {
		_, err = r.CreateFile(bad, 0o600)
		require.ErrorIs(t, err, ErrName, bad)
	}
}

func TestUnlinkAndMkdir(t *testing.T) {
	r, _, dir := newRoot(t)
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	d, err := root.Mkdir("d", 0o700)
	require.NoError(t, err)
	st, err := d.Stat()
	require.NoError(t, err)
	assert.True(t, st.IsDir())
	assert.Equal(t, uint32(0o700), st.Perm())
	require.NoError(t, d.Close())
	_, err = root.Mkdir("d", 0o700)
	require.ErrorIs(t, err, fs.ErrExist)
	require.NoError(t, root.Unlink("d", true))
	assert.NoDirExists(t, filepath.Join(dir, "d"))
}

// rawSetXattr sets any attribute, including the ACL ones SetXattr refuses,
// to build deliberately wrong fixtures.
func rawSetXattr(t *testing.T, f *File, name string, v []byte) {
	t.Helper()
	fd, done, err := f.use()
	require.NoError(t, err)
	defer done()
	require.NoError(t, unix.Fsetxattr(fd, name, v, 0))
}

func TestSetXattrRefusesACLNames(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("x", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	for _, n := range []string{XattrACLAccess, XattrACLDefault, "system.posix_acl_other"} {
		require.ErrorIs(t, f.SetXattr(n, []byte("x")), ErrReservedXattr, n)
	}
}

func TestOpenFileRefusesPathAndTrunc(t *testing.T) {
	r, _, dir := newRoot(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("data"), 0o600))
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	for _, fl := range []int{unix.O_PATH, unix.O_RDWR | unix.O_TRUNC, unix.O_RDWR | unix.O_CREAT} {
		_, err := r.OpenFile("f", fl)
		require.Error(t, err)
		_, err = root.OpenFile("f", fl)
		require.Error(t, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "f"))
	require.NoError(t, err)
	assert.Equal(t, "data", string(got), "nothing was truncated")
}

func TestChmodMasksSpecialBits(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("m", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	require.NoError(t, f.Chmod(0o4755))
	st, err := f.Stat()
	require.NoError(t, err)
	assert.Equal(t, uint32(0o755), st.Perm(), "setuid is never set")
}

func TestConcurrentSyncsCannotSucceedAfterAFault(t *testing.T) {
	r, _, _ := newRoot(t)
	var calls atomic.Int32
	r.sys.fsync = func(fd int) error {
		if calls.Add(1) == 1 {
			time.Sleep(50 * time.Millisecond)
			return unix.EIO
		}
		return nil // a kernel that reports a writeback error only once
	}
	f, err := r.CreateFile("c", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = f.Sync()
		}()
	}
	wg.Wait()
	for _, e := range errs {
		require.ErrorIs(t, e, ErrFaulted, "no caller may get a false success after the error")
	}
	assert.Equal(t, int32(1), calls.Load(), "the fd is not fsynced again")
}

func TestSyncFailsIfAnotherHandleLatchedDuringIt(t *testing.T) {
	r, _, _ := newRoot(t)
	a, err := r.CreateFile("a", 0o600)
	require.NoError(t, err)
	defer func() { _ = a.Close() }()
	r.sys.fsync = func(int) error {
		_ = r.Latch().Record("fsync", "other", unix.EIO) // a fault elsewhere meanwhile
		return nil
	}
	require.ErrorIs(t, a.Sync(), ErrFaulted)
}

func TestIOFaultsOnOtherCallsLatch(t *testing.T) {
	eio := func(string) error { return unix.EIO }
	tests := []struct {
		name   string
		inject func(*Root)
		do     func(*testing.T, *Root, *File) error
	}{
		{"ftruncate", func(r *Root) { r.sys.ftruncate = func(int, int64) error { return eio("") } },
			func(_ *testing.T, _ *Root, f *File) error { return f.Truncate(10) }},
		{"fallocate", func(r *Root) { r.sys.fallocate = func(int, uint32, int64, int64) error { return eio("") } },
			func(_ *testing.T, _ *Root, f *File) error { return f.Allocate(0, 4096, true) }},
		{"pwrite", func(r *Root) { r.sys.pwrite = func(int, []byte, int64) (int, error) { return 0, eio("") } },
			func(_ *testing.T, _ *Root, f *File) error { _, err := f.WriteAt([]byte("x"), 0); return err }},
		{"unlinkat", func(r *Root) { r.sys.unlinkat = func(int, string, int) error { return eio("") } },
			func(t *testing.T, r *Root, f *File) error {
				d, err := r.Dir()
				require.NoError(t, err)
				defer func() { _ = d.Close() }()
				return d.Unlink("victim", false)
			}},
		{"renameat2", func(r *Root) {
			r.sys.renameat2 = func(int, string, int, string, uint) error { return eio("") }
		}, func(t *testing.T, r *Root, f *File) error {
			d, err := r.Dir()
			require.NoError(t, err)
			defer func() { _ = d.Close() }()
			return Rename(d, "victim", d, "other", RenameNoReplace)
		}},
		{"mkdirat", func(r *Root) { r.sys.mkdirat = func(int, string, uint32) error { return eio("") } },
			func(t *testing.T, r *Root, f *File) error {
				d, err := r.Dir()
				require.NoError(t, err)
				defer func() { _ = d.Close() }()
				_, err = d.Mkdir("sub", 0o700)
				return err
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, _, _ := newRoot(t)
			f, err := r.CreateFile("victim", 0o600)
			require.NoError(t, err)
			defer func() { _ = f.Close() }()
			tt.inject(r)
			err = tt.do(t, r, f)
			require.ErrorIs(t, err, ErrFaulted)
			require.NotNil(t, r.Latch().Fault())
			assert.Equal(t, tt.name, r.Latch().Fault().Op)
			require.ErrorIs(t, f.Sync(), ErrFaulted, "once latched nothing is fsynced")
		})
	}

	t.Run("ENOSPC does not latch", func(t *testing.T) {
		r, _, _ := newRoot(t)
		f, err := r.CreateFile("victim", 0o600)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		r.sys.fallocate = func(int, uint32, int64, int64) error { return unix.ENOSPC }
		err = f.Allocate(0, 4096, true)
		require.ErrorIs(t, err, unix.ENOSPC)
		require.NoError(t, r.Latch().Check())
	})
}

func TestWriteReturningZeroIsAnError(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("z", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	r.sys.pwrite = func(int, []byte, int64) (int, error) { return 0, nil }
	_, err = f.WriteAt([]byte("abc"), 0)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.NoError(t, r.Latch().Check(), "a short write is not an I/O fault")
}

func TestStatxWithoutBirthTimeIsRefused(t *testing.T) {
	r, _, _ := newRoot(t)
	f, err := r.CreateFile("b", 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	r.sys.statx = func(dirfd int, path string, flags, mask int, st *unix.Statx_t) error {
		if err := unix.Statx(dirfd, path, flags, mask, st); err != nil {
			return err
		}
		st.Mask &^= unix.STATX_BTIME
		return nil
	}
	st, err := f.Statx()
	require.ErrorIs(t, err, ErrNoBtime)
	assert.True(t, st.IsRegular(), "the rest of the stat is still returned")
	assert.True(t, st.Btime.IsZero())
}

func TestRenameDurableChecksBothLatches(t *testing.T) {
	r1, _, d1 := newRoot(t)
	r2, _, d2 := newRoot(t)
	require.NoError(t, os.WriteFile(filepath.Join(d1, "f"), nil, 0o600))
	a, err := r1.Dir()
	require.NoError(t, err)
	defer func() { _ = a.Close() }()
	b, err := r2.Dir()
	require.NoError(t, err)
	defer func() { _ = b.Close() }()
	_ = r2.Latch().Record("fsync", "x", unix.EIO)
	err = RenameDurable(a, "f", b, "f", RenameNoReplace)
	require.ErrorIs(t, err, ErrFaulted)
	assert.FileExists(t, filepath.Join(d1, "f"))
	assert.NoFileExists(t, filepath.Join(d2, "f"))
}

func TestClosedRootRefusesLookups(t *testing.T) {
	r, _, _ := newRoot(t)
	require.NoError(t, r.Close())
	_, err := r.OpenFile("x", unix.O_RDONLY)
	require.ErrorIs(t, err, ErrClosed)
	_, err = r.CreateFile("x", 0o600)
	require.ErrorIs(t, err, ErrClosed)
}

func TestCopySparseNeverCopiesPastTheStartingSize(t *testing.T) {
	const mib = 1 << 20
	mk := func(t *testing.T, r *Root, name string, size int64, extents ...[2]int64) *File {
		t.Helper()
		f, err := r.CreateFile(name, 0o600)
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
		require.NoError(t, f.Truncate(size))
		for _, e := range extents {
			_, err := f.WriteAt(bytes.Repeat([]byte{0x5A}, int(e[1]-e[0])), e[0])
			require.NoError(t, err)
		}
		require.NoError(t, f.Sync())
		return f
	}
	// grow appends one MiB of data at off to the source after the first chunk.
	grow := func(t *testing.T, r *Root, src *File, off int64) {
		var once sync.Once
		r.afterCopyChunk = func() {
			once.Do(func() {
				_, err := src.WriteAt(bytes.Repeat([]byte{0xA5}, mib), off)
				require.NoError(t, err)
			})
		}
	}
	probeSparse := func(t *testing.T, f *File) {
		t.Helper()
		st, err := f.Stat()
		require.NoError(t, err)
		if st.Blocks*512 >= st.Size {
			t.Skip("the runner filesystem does not keep holes")
		}
	}

	t.Run("hole after growth is clamped", func(t *testing.T) {
		r, _, _ := newRoot(t)
		// data [0,1M), hole, data [2M,3M); size 3M. After the first chunk the
		// second extent grows to [2M,4M): SEEK_HOLE then answers 4M.
		src := mk(t, r, "src", 3*mib, [2]int64{0, mib}, [2]int64{2 * mib, 3 * mib})
		probeSparse(t, src)
		dst, err := r.CreateFile("dst", 0o600)
		require.NoError(t, err)
		defer func() { _ = dst.Close() }()
		grow(t, r, src, 3*mib)
		n, err := CopySparse(context.Background(), dst, src)
		require.NoError(t, err)
		assert.Equal(t, int64(2*mib), n, "nothing beyond the starting size is copied")
		st, err := dst.Stat()
		require.NoError(t, err)
		assert.Equal(t, int64(3*mib), st.Size)
	})

	t.Run("data found beyond the starting size is ignored", func(t *testing.T) {
		r, _, _ := newRoot(t)
		// data [0,1M) and a trailing hole to 4M; the source then gets data at 5M.
		src := mk(t, r, "src", 4*mib, [2]int64{0, mib})
		probeSparse(t, src)
		dst, err := r.CreateFile("dst", 0o600)
		require.NoError(t, err)
		defer func() { _ = dst.Close() }()
		grow(t, r, src, 5*mib)
		n, err := CopySparse(context.Background(), dst, src)
		require.NoError(t, err)
		assert.Equal(t, int64(mib), n)
		st, err := dst.Stat()
		require.NoError(t, err)
		assert.Equal(t, int64(4*mib), st.Size)
	})
}
