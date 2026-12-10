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
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/helper"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/helper/helpertest"
)

// TestQcow2CacheEndToEnd: the image cache converts a qcow2 image with the
// real runner, a stand-in vmm helper that spawns the launcher's test build,
// and the static qemu-img under the qemu-img profiles' filters and Landlock
// rules: the download is digest-checked, qemu-img info pre-checks it, qemu-img
// convert writes the raw image into the staging on the pool, and the raw
// image is published agent-only with its own digest. A qcow2 image naming a
// backing file is refused before anything runs. It runs when the launcher
// test build with the static qemu-img is present (make verify-qemu-img
// test-launcher), and skips otherwise.
func TestQcow2CacheEndToEnd(t *testing.T) {
	dir := helpertest.LauncherDir(t)
	q := helpertest.QemuImg(dir)
	work := t.TempDir()
	rawPath, qcowPath := filepath.Join(work, "in.raw"), filepath.Join(work, "src.qcow2")
	raw := make([]byte, 4<<20)
	_, err := rand.Read(raw[:1<<20])
	require.NoError(t, err)
	copy(raw[3<<20:], "the last megabyte")
	require.NoError(t, os.WriteFile(rawPath, raw, 0o600))
	out, err := exec.Command(q, "convert", "-q", "-f", "raw", "-O", "qcow2", rawPath, qcowPath).CombinedOutput() // #nosec G204 -- the test build's qemu-img
	require.NoError(t, err, "make the source: %s", out)
	src, err := os.ReadFile(qcowPath) // #nosec G304 -- a test file
	require.NoError(t, err)

	x := newCx(t)
	vmm := &helpertest.VMM{}
	h := &helpertest.Helper{Start: helpertest.LauncherSpawn(t, dir)}
	conv, err := helper.NewConverter(h, helpertest.Gate{testPool: x.pools.dir}, helpertest.Fence(t, vmm))
	require.NoError(t, err)
	x.o.Converter = conv
	x.open()

	x.serve("/img/a.qcow2", src)
	r := x.qreq("/img/a.qcow2", src)
	img, err := x.acquire(r)
	if err != nil {
		x.mu.Lock()
		t.Logf("cache log:\n%s", x.logs.String())
		x.mu.Unlock()
	}
	require.NoError(t, err)
	assert.Equal(t, uint64(len(raw)), img.Size)
	assert.Equal(t, raw, readImage(t, img), "the published image is the source's raw content")
	require.NoError(t, img.Close())
	rec, ok := x.cacheEntry(r)
	require.True(t, ok)
	sum := sha256.Sum256(raw)
	assert.Equal(t, sum[:], rec.GetRawSha256())
	assert.Equal(t, uint64(len(src)), rec.GetSourceSize())
	published := x.path(dirSha256, entryName(r.Digest[:], FormatQCOW2), imageName)
	_, err = unix.Getxattr(published, fsx.XattrACLAccess, make([]byte, 256))
	assert.True(t, errors.Is(err, unix.ENODATA), "the published image carries no access ACL (%v)", err)
	var st unix.Stat_t
	require.NoError(t, unix.Stat(published, &st))
	assert.Equal(t, uint32(imageMode), st.Mode&0o7777)
	assert.Equal(t, uint32(1), uint32(st.Nlink)) // #nosec G115 -- a link count
	ev := strings.Join(h.Events(), ",")
	assert.Contains(t, ev, "spawn PROFILE_QEMU_IMG_INFO")
	assert.Contains(t, ev, "spawn PROFILE_QEMU_IMG_CONVERT")
	assert.Empty(t, x.names(dirTmp))

	// A backing file: refused by the header check, nothing spawned.
	basePath, backed := filepath.Join(work, "base.raw"), filepath.Join(work, "backed.qcow2")
	require.NoError(t, os.WriteFile(basePath, raw[:1<<20], 0o600))
	out, err = exec.Command(q, "create", "-q", "-f", "qcow2", "-b", basePath, "-F", "raw", backed).CombinedOutput() // #nosec G204 -- the test build's qemu-img
	require.NoError(t, err, "make the backed image: %s", out)
	bsrc, err := os.ReadFile(backed) // #nosec G304 -- a test file
	require.NoError(t, err)
	x.serve("/img/backed.qcow2", bsrc)
	n := len(h.Events())
	_, err = x.acquire(x.qreq("/img/backed.qcow2", bsrc))
	requireReason(t, err, ReasonFormatUnsupported, "")
	for _, e := range h.Events()[n:] {
		assert.False(t, strings.HasPrefix(e, "spawn"), "a refused image reached the helper: %v", h.Events()[n:])
	}
	assert.Empty(t, x.names(dirTmp))
	assert.NotEmpty(t, vmm.Kills(), "the discard killed the operation's leaf first")
}
