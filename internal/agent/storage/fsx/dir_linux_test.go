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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadDirNamesSortedAndOffsetIndependent(t *testing.T) {
	r, _, dir := newRoot(t)
	for _, n := range []string{"b", "a", "c"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, n), nil, 0o600))
	}
	d, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = d.Close() }()
	for range 2 { // a second read gives the same list: the handle's offset is not used
		names, err := d.ReadDirNames()
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b", "c"}, names)
	}
}

func TestReserveMarkerAndWriteReservedDoNotSync(t *testing.T) {
	r, rec, dir := newRoot(t)
	d, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = d.Close() }()
	rec.reset()
	f, err := ReserveMarker(d, "m.part", 4096)
	skipUnsupported(t, "fallocate", err)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	require.NoError(t, f.WriteReserved([]byte("hello")))
	require.NotContains(t, rec.ops(), "fsync", "ReserveMarker and WriteReserved leave the fsync to the caller")
	require.ErrorIs(t, f.WriteReserved(make([]byte, 4097)), ErrNotPreallocated)
	got, err := os.ReadFile(filepath.Join(dir, "m.part"))
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))
	plain, err := d.CreateFile("plain", 0o600)
	require.NoError(t, err)
	defer func() { _ = plain.Close() }()
	require.ErrorIs(t, plain.WriteReserved([]byte("x")), ErrNotPreallocated)
}

func TestFSUUIDAndProjectIDProbes(t *testing.T) {
	r, _, _ := newRoot(t)
	d, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = d.Close() }()
	u, err := d.FSUUID()
	if err != nil {
		require.ErrorIs(t, err, ErrUnsupported, "an absent FS_IOC_GETFSUUID is reported as unsupported")
		t.Logf("FS_IOC_GETFSUUID is not available: %v", err)
	} else {
		require.NotEqual(t, [16]byte{}, u)
		t.Logf("FS_IOC_GETFSUUID is available on the runner filesystem: %x", u)
	}
	if _, err := d.ProjectID(); err != nil {
		require.ErrorIs(t, err, ErrUnsupported)
	}
}

func TestStrictPathRefusesSymlinkedComponents(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(real, "pool"), 0o700))
	require.NoError(t, os.Symlink(real, filepath.Join(base, "link")))
	r, err := OpenRoot(filepath.Join(real, "pool"), Options{StrictPath: true})
	require.NoError(t, err)
	_ = r.Close()
	_, err = OpenRoot(filepath.Join(base, "link", "pool"), Options{StrictPath: true})
	require.ErrorIs(t, err, ErrEscape, "a symlinked intermediate component is refused")
	r, err = OpenRoot(filepath.Join(base, "link", "pool"), Options{})
	require.NoError(t, err, "without StrictPath only the last component must not be a link")
	_ = r.Close()
	_, err = OpenRoot("relative/path", Options{StrictPath: true})
	require.ErrorIs(t, err, ErrEscape)
}

func TestMountRoot(t *testing.T) {
	r, _, _ := newRoot(t)
	d, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = d.Close() }()
	isRoot, err := d.MountRoot()
	skipUnsupported(t, "STATX_ATTR_MOUNT_ROOT", err)
	require.NoError(t, err)
	require.False(t, isRoot, "a temporary directory is not a mount root")
	slash, err := OpenRoot("/", Options{StrictPath: true})
	require.NoError(t, err)
	defer func() { _ = slash.Close() }()
	sd, err := slash.Dir()
	require.NoError(t, err)
	defer func() { _ = sd.Close() }()
	isRoot, err = sd.MountRoot()
	require.NoError(t, err)
	require.True(t, isRoot, "/ is a mount root")
}
