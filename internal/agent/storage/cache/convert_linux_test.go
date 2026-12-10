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

package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// refusedErr is a converter's refusal of the image.
type refusedErr struct{}

func (refusedErr) Error() string      { return "the image is refused" }
func (refusedErr) ImageRefused() bool { return true }

// fakeConverter stands in for the confined converter: Info reports the
// source's size (or virtual), Convert writes the source with every byte
// inverted (so the raw image differs from the source), Kill records whether
// the operation's staging still existed when it ran.
type fakeConverter struct {
	x *cx

	mu       sync.Mutex
	events   []string
	virtual  uint64
	infoErr  error
	convErr  error
	killErr  error
	leaveACL bool
	// link adds a second name to the output.
	link bool
	// block makes Convert wait for its context (started is closed first).
	block   bool
	started chan struct{}
}

func (f *fakeConverter) add(ev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

func (f *fakeConverter) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *fakeConverter) Info(_ context.Context, _ [16]byte, pool string, src *os.File, _ uint64) (uint64, error) {
	f.add("info")
	if pool != testPool {
		return 0, errors.New("wrong pool")
	}
	if fl, err := unix.FcntlInt(src.Fd(), unix.F_GETFL, 0); err != nil || fl&unix.O_ACCMODE != unix.O_RDONLY {
		return 0, errors.New("the source is not read-only")
	}
	if f.infoErr != nil {
		return 0, f.infoErr
	}
	if f.virtual != 0 {
		return f.virtual, nil
	}
	st, err := src.Stat()
	if err != nil {
		return 0, err
	}
	return uint64(st.Size()), nil
}

func (f *fakeConverter) Convert(ctx context.Context, _ [16]byte, _ string, src, out *os.File, size uint64) error {
	f.add("convert")
	if f.block {
		close(f.started)
		<-ctx.Done()
		return ctx.Err()
	}
	if f.convErr != nil {
		return f.convErr
	}
	b, err := io.ReadAll(io.NewSectionReader(src, 0, 1<<40))
	if err != nil {
		return err
	}
	if uint64(len(b)) > size {
		return errors.New("output too small")
	}
	if _, err := out.WriteAt(invert(b), 0); err != nil {
		return err
	}
	if f.link {
		// A second name in the operation's staging directory.
		names, err := os.ReadDir(f.x.path(dirTmp))
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := os.Link(f.x.path(dirTmp, n.Name(), imageName), f.x.path(dirTmp, n.Name(), "extra")); err != nil {
				return err
			}
		}
	}
	if f.leaveACL {
		if err := unix.Fsetxattr(int(out.Fd()), fsx.XattrACLAccess, fsx.EncodeACL(fsx.ModelAFileACL(4242, fsx.PermR)), 0); err != nil {
			f.x.t.Skipf("no POSIX ACLs on the test file system: %v", err)
		}
	}
	return nil
}

func (f *fakeConverter) Kill(_ context.Context, op [16]byte) error {
	state := "gone"
	if _, err := os.Stat(f.x.path(dirTmp, opName(op[:]))); err == nil {
		state = "present"
	}
	f.add("kill:" + state)
	return f.killErr
}

func invert(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		out[i] = ^c
	}
	return out
}

// withConverter reopens the cache with a fake converter.
func (x *cx) withConverter() *fakeConverter {
	f := &fakeConverter{x: x, started: make(chan struct{})}
	x.o.Converter = f
	x.open()
	return f
}

func (x *cx) qreq(path string, src []byte) Request {
	return Request{Pool: testPool, URL: x.f.url(path), Digest: sha256.Sum256(src), Format: FormatQCOW2}
}

func readImage(t *testing.T, img *Image) []byte {
	t.Helper()
	b := make([]byte, img.Size)
	n, err := img.File.ReadAt(b, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	return b[:n]
}

// A qcow2 image is refused without a converter (IMAGE_FORMAT_UNSUPPORTED,
// nothing downloaded), and converted with one: the source is downloaded and
// digest-checked, pre-checked, converted into the staging and published
// raw, keyed by the source digest and format; the entry records the raw
// image's own digest and size, so a hit verifies and the deep scrub passes.
func TestQcow2Publish(t *testing.T) {
	x := newCx(t)
	src := testImage()
	x.serve("/img/a.qcow2", src)
	_, err := x.acquire(x.qreq("/img/a.qcow2", src))
	requireReason(t, err, ReasonFormatUnsupported, "")
	assert.Zero(t, x.hitCount("/img/a.qcow2"), "refused before any download")

	conv := x.withConverter()
	r := x.qreq("/img/a.qcow2", src)
	img := x.mustAcquire(r)
	raw := invert(src)
	assert.Equal(t, raw, readImage(t, img))
	assert.Equal(t, uint64(len(raw)), img.Size)
	require.NoError(t, img.Close())
	assert.Equal(t, []string{"info", "convert"}, conv.list(), "a conversion that succeeded kills nothing")
	rec, ok := x.cacheEntry(r)
	require.True(t, ok)
	sum := sha256.Sum256(raw)
	assert.Equal(t, sum[:], rec.GetRawSha256(), "the entry records the raw image's digest")
	assert.Equal(t, uint64(len(raw)), rec.GetRawSize())
	assert.Equal(t, uint64(len(src)), rec.GetSourceSize())
	assert.Equal(t, []string{imageName}, x.names(dirSha256+"/"+entryName(r.Digest[:], FormatQCOW2)), "the source is not kept")
	assert.Empty(t, x.names(dirTmp))
	st, err := os.Stat(x.path(dirSha256, entryName(r.Digest[:], FormatQCOW2), imageName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(imageMode), st.Mode().Perm())

	// A hit, and the scrub, verify the converted image.
	require.NoError(t, x.mustAcquire(r).Close())
	assert.Equal(t, 1, x.hitCount("/img/a.qcow2"))
	res, err := x.c.Scrub(context.Background(), testPool)
	require.NoError(t, err)
	assert.Equal(t, ScrubResult{Checked: 1}, res)

	// The same digest as a raw image is another entry.
	rr := x.req("/img/a.qcow2", src)
	img = x.mustAcquire(rr)
	assert.Equal(t, src, readImage(t, img))
	require.NoError(t, img.Close())
	assert.Len(t, x.names(dirSha256), 2)
}

// A refusal of the image by the pre-check or the conversion, or a failure of
// the converter, discards the staging after the operation's helper leaf was
// killed (guard storage-helper-kill-first); the publish ends not performed
// and the requester gets IMAGE_FORMAT_UNSUPPORTED for a refusal, a closed
// internal reason otherwise.
func TestQcow2FailuresDiscardAfterKill(t *testing.T) {
	for name, tc := range map[string]struct {
		info, conv error
		reason     Reason
	}{
		"info refused":    {info: refusedErr{}, reason: ReasonFormatUnsupported},
		"convert refused": {conv: refusedErr{}, reason: ReasonFormatUnsupported},
		"info failed":     {info: errors.New("helper down"), reason: ReasonInternal},
		"convert failed":  {conv: errors.New("file changed"), reason: ReasonInternal},
	} {
		t.Run(name, func(t *testing.T) {
			x := newCx(t)
			src := testImage()
			x.serve("/img/a.qcow2", src)
			conv := x.withConverter()
			conv.infoErr, conv.convErr = tc.info, tc.conv
			_, err := x.acquire(x.qreq("/img/a.qcow2", src))
			requireReason(t, err, tc.reason, "")
			ev := conv.list()
			require.NotEmpty(t, ev)
			assert.Equal(t, "kill:present", ev[len(ev)-1], "the leaf is killed while the staging still exists, before it is removed")
			assert.Empty(t, x.names(dirTmp))
			assert.Empty(t, x.names(dirSha256))
			ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
			require.Len(t, ops, 1)
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
		})
	}
}

// A conversion whose helper leaf cannot be killed leaves its staging and
// open intent alone; recovery kills the leaf first and only then removes the
// staging (guard storage-helper-kill-first).
func TestQcow2KillFailureLeftToRecovery(t *testing.T) {
	x := newCx(t)
	src := testImage()
	x.serve("/img/a.qcow2", src)
	conv := x.withConverter()
	conv.convErr = errors.New("file changed")
	conv.killErr = errors.New("the scope is not verified")
	_, err := x.acquire(x.qreq("/img/a.qcow2", src))
	requireReason(t, err, ReasonInternal, "")
	require.Len(t, x.names(dirTmp), 1, "the staging is kept while a helper may hold it")
	ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, ops, 1)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_INTENT, ops[0].GetSubStep())

	// Recovery cannot kill either: the operation stays open and recovery
	// fails, the staging stays.
	x.c.Close()
	x.pools.reopen()
	x.pools.setState(false, true)
	x.c = nil
	x.open()
	require.Error(t, x.c.Recover(context.Background(), testPool))
	require.Len(t, x.names(dirTmp), 1)

	conv.killErr = nil
	conv.mu.Lock()
	conv.events = nil
	conv.mu.Unlock()
	require.NoError(t, x.c.Recover(context.Background(), testPool))
	assert.Equal(t, []string{"kill:present"}, conv.list())
	assert.Empty(t, x.names(dirTmp))
	ops = x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
}

// An agent stopped during a conversion: the conversion is cancelled with
// the cache (the runner kills its leaf) and its staging is left with its
// intent; recovery kills the operation's helper leaf, and confirms it, before
// it removes the staging, and ends the publish not performed. Without a
// converter to kill it, recovery refuses to remove anything (guard
// storage-helper-kill-first).
func TestQcow2RecoveryKillsBeforeCleanup(t *testing.T) {
	x := newCx(t)
	src := testImage()
	x.serve("/img/a.qcow2", src)
	conv := x.withConverter()
	conv.block = true
	done := make(chan error, 1)
	go func() {
		_, err := x.acquire(x.qreq("/img/a.qcow2", src))
		done <- err
	}()
	select {
	case <-conv.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the conversion did not start")
	}
	x.c.Close()
	require.Error(t, <-done)
	require.Len(t, x.names(dirTmp), 1, "a shutdown leaves the staging to recovery")
	assert.Equal(t, []string{"info", "convert"}, conv.list())

	// Without a converter: nothing is removed.
	x.o.Converter = nil
	x.pools.reopen()
	x.pools.setState(false, true)
	x.c = nil
	x.open()
	err := x.c.Recover(context.Background(), testPool)
	require.ErrorIs(t, err, errNoConverter)
	require.Len(t, x.names(dirTmp), 1)

	x.o.Converter = conv
	x.open()
	require.NoError(t, x.c.Recover(context.Background(), testPool))
	ev := conv.list()
	require.Equal(t, "kill:present", ev[len(ev)-1], "recovery kills the leaf while the staging still exists")
	assert.Empty(t, x.names(dirTmp))
	ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, ops, 1)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
}

// A converted publish that crashed after its publishing record is rolled
// forward by recovery, which records the raw image's own digest (hashed
// from the verified file), after the leaf kill.
func TestQcow2RecoveryRollsForward(t *testing.T) {
	x := newCx(t)
	src := testImage()
	x.serve("/img/a.qcow2", src)
	conv := x.withConverter()
	x.h.crash = func(p string) bool { return p == "publish-publishing" }
	x.open()
	r := x.qreq("/img/a.qcow2", src)
	_, err := x.acquire(r)
	require.Error(t, err)
	_, ok := x.cacheEntry(r)
	require.False(t, ok)
	x.restart()
	rec, ok := x.cacheEntry(r)
	require.True(t, ok)
	sum := sha256.Sum256(invert(src))
	assert.Equal(t, sum[:], rec.GetRawSha256())
	assert.Equal(t, uint64(len(src)), rec.GetSourceSize())
	assert.Contains(t, conv.list(), "kill:present")
	res, err := x.c.Scrub(context.Background(), testPool)
	require.NoError(t, err)
	assert.Equal(t, ScrubResult{Checked: 1}, res)
}

// A converted image that is not agent-only (it still carries an access
// ACL, or has a second link) is never published: the cache checks it on its
// own descriptor before it stamps or records it (guard
// cache-converted-acl-check).
func TestQcow2PublishRefusesNotAgentOnly(t *testing.T) {
	for name, set := range map[string]func(*fakeConverter){
		"access ACL":  func(f *fakeConverter) { f.leaveACL = true },
		"second link": func(f *fakeConverter) { f.link = true },
	} {
		t.Run(name, func(t *testing.T) {
			x := newCx(t)
			src := testImage()
			x.serve("/img/a.qcow2", src)
			conv := x.withConverter()
			set(conv)
			_, err := x.acquire(x.qreq("/img/a.qcow2", src))
			requireReason(t, err, ReasonInternal, "")
			assert.Empty(t, x.names(dirSha256), "nothing is published")
			assert.Empty(t, x.names(dirTmp), "the output is discarded")
			ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
			require.Len(t, ops, 1)
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
		})
	}
}

// The output's virtual size is reserved before the output is created: a
// pool with room for the download but not for the raw image refuses the
// conversion with INSUFFICIENT_SPACE (guard cache-convert-reserves-output),
// and an image above the virtual-size cap is refused.
func TestQcow2ReservesOutputSpace(t *testing.T) {
	x := newCx(t)
	src := testImage()
	x.serve("/img/a.qcow2", src)
	conv := x.withConverter()
	conv.virtual = 64 << 20
	x.pools.setSpace(uint64(len(src))+x.o.HeadroomBytes+(1<<20), 1<<40)
	_, err := x.acquire(x.qreq("/img/a.qcow2", src))
	requireReason(t, err, ReasonInsufficientSpace, "")
	assert.Equal(t, []string{"info", "kill:present"}, conv.list(), "nothing was converted")
	assert.Empty(t, x.names(dirTmp))

	x.pools.setSpace(1<<40, 4<<40)
	x.o.MaxVirtualBytes = 32 << 20
	x.open()
	_, err = x.acquire(x.qreq("/img/a.qcow2", src))
	requireReason(t, err, ReasonFormatUnsupported, "")
}

// A converted image is hashed while the publish can still be cancelled: a
// publish abandoned during the hash is an ordinary discard before the
// publishing record (the leaf killed first, the staging removed, the
// operation not performed), and nothing is published (guard
// cache-hash-before-detach).
func TestQcow2HashCancellable(t *testing.T) {
	x := newCx(t)
	src := testImage()
	x.serve("/img/a.qcow2", src)
	conv := x.withConverter()
	x.h.beforeHash = func(abandon func()) { abandon() }
	x.open()
	r := x.qreq("/img/a.qcow2", src)
	_, err := x.acquire(r)
	requireReason(t, err, ReasonFetchFailed, SubAbandoned)
	_, ok := x.cacheEntry(r)
	assert.False(t, ok, "nothing is published")
	assert.Empty(t, x.names(dirTmp))
	assert.Empty(t, x.names(dirSha256))
	ev := conv.list()
	assert.Equal(t, "kill:present", ev[len(ev)-1])
	ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, ops, 1)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
	assert.Equal(t, npAbandoned, ops[0].GetHoldReason())
	assert.Empty(t, ops[0].GetStagedIdentity(), "no publishing record was written")
}

// The publishing record of a converted image holds its raw digest; a
// roll-forward publishes the staged file only when its hash matches it. A
// staged image whose bytes changed in place (same inode, size, stamp and
// mode) is quarantined and the publish ends not performed (guard
// cache-roll-forward-raw-digest).
func TestQcow2RollForwardChecksRawDigest(t *testing.T) {
	x := newCx(t)
	src := testImage()
	x.serve("/img/a.qcow2", src)
	x.withConverter()
	x.h.crash = func(p string) bool { return p == "publish-publishing" }
	x.open()
	r := x.qreq("/img/a.qcow2", src)
	_, err := x.acquire(r)
	require.Error(t, err)
	ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, ops, 1)
	sum := sha256.Sum256(invert(src))
	assert.Equal(t, sum[:], ops[0].GetRawSha256(), "the publishing record holds the raw digest")
	names := x.names(dirTmp)
	require.Len(t, names, 1)
	staged := x.path(dirTmp, names[0], imageName)
	require.NoError(t, os.Chmod(staged, 0o600))
	f, err := os.OpenFile(staged, os.O_WRONLY, 0) // #nosec G304 -- a test file
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{0x42}, 7)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Chmod(staged, imageMode))

	x.restart()
	_, ok := x.cacheEntry(r)
	assert.False(t, ok, "a staged image that does not match its digest is not published")
	assert.Empty(t, x.names(dirSha256))
	ops = x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
	assert.Equal(t, npLost, ops[0].GetHoldReason())

	// A raw publish records the source digest.
	img := x.mustAcquire(x.req("/img/a.qcow2", src))
	require.NoError(t, img.Close())
	srcSum := sha256.Sum256(src)
	for _, op := range x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH) {
		if op.GetTarget().GetFormat() == string(FormatRaw) {
			assert.Equal(t, srcSum[:], op.GetRawSha256())
		}
	}
}

// TestDup: an fsx handle's duplicate shares its access mode and survives
// as a separate descriptor.
func TestDup(t *testing.T) {
	x := newCx(t)
	root, err := x.pools.Root(testPool, false)
	require.NoError(t, err)
	tmp, err := root.OpenDir(dirTmp)
	require.NoError(t, err)
	defer func() { _ = tmp.Close() }()
	f, err := tmp.CreateFile("dup", 0o600)
	require.NoError(t, err)
	d, err := f.Dup()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = d.WriteAt([]byte("x"), 0)
	require.NoError(t, err, "the duplicate is open read-write after the handle closed")
	fl, err := unix.FcntlInt(d.Fd(), unix.F_GETFD, 0)
	require.NoError(t, err)
	assert.NotZero(t, fl&unix.FD_CLOEXEC)
	require.NoError(t, d.Close())
	got, err := os.ReadFile(x.path(dirTmp, "dup"))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(got, []byte("x")))
}

// TestPublishDeadlineDefault: the default publish deadline is the download's
// total timeout, plus, with a converter, the conversion and hash of the
// virtual size at the floor rate, bounded at 24 hours; an explicit deadline
// is kept.
func TestPublishDeadlineDefault(t *testing.T) {
	const maxImage = DefaultMaxImageBytes
	base := DefaultTotalTimeout(maxImage)
	conv := func(virtual uint64) time.Duration { return time.Duration(virtual/convertFloorRate) * time.Second }

	assert.Equal(t, base, DefaultPublishDeadline(maxImage, DefaultMaxVirtualBytes, false), "no converter: the download only")
	assert.Equal(t, base+conv(DefaultMaxVirtualBytes), DefaultPublishDeadline(maxImage, DefaultMaxVirtualBytes, true))
	assert.Greater(t, DefaultPublishDeadline(maxImage, DefaultMaxVirtualBytes, true), base)
	assert.Equal(t, base+24*time.Hour, DefaultPublishDeadline(maxImage, 1<<62, true), "bounded above")

	tests := []struct {
		name string
		conv bool
		set  time.Duration
		want time.Duration
	}{
		{"no converter", false, 0, base},
		{"converter", true, 0, base + conv(DefaultMaxVirtualBytes)},
		{"explicit", true, time.Minute, time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			x := newCx(t)
			if tc.conv {
				x.o.Converter = &fakeConverter{x: x, started: make(chan struct{})}
			}
			x.o.PublishDeadline = tc.set
			x.open()
			assert.Equal(t, tc.want, x.c.o.PublishDeadline)
		})
	}
}
