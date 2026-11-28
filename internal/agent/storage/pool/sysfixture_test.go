//go:build virtrigaud_dev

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

package pool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// sysFixture builds a synthetic sysfs tree, udev database and by-uuid link
// directory, shaped like the real ones (relative symlinks, attributes as
// files), so that the identity probe runs unchanged on it.
type sysFixture struct {
	t     *testing.T
	root  string
	paths SysPaths
}

func newSysFixture(t *testing.T) *sysFixture {
	t.Helper()
	root := t.TempDir()
	f := &sysFixture{t: t, root: root, paths: SysPaths{
		Sys: filepath.Join(root, "sys"), UdevData: filepath.Join(root, "udev"), ByUUID: filepath.Join(root, "by-uuid"),
		MountInfo: filepath.Join(root, "mountinfo"), Proc: filepath.Join(root, "proc"),
	}}
	for _, d := range []string{"sys/dev/block", "sys/class/block", "sys/devices", "udev", "by-uuid", "proc"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, d), 0o755))
	}
	return f
}

// dev creates the device node directory rel (under sys/devices), with its
// dev file and attributes (relative paths, for example "dm/uuid"), and the
// dev/block and class/block links to it. It returns the directory.
func (f *sysFixture) dev(rel, majmin string, attrs map[string]string) string {
	f.t.Helper()
	dir := filepath.Join(f.paths.Sys, "devices", rel)
	require.NoError(f.t, os.MkdirAll(dir, 0o755))
	require.NoError(f.t, os.WriteFile(filepath.Join(dir, "dev"), []byte(majmin+"\n"), 0o644))
	for k, v := range attrs {
		p := filepath.Join(dir, filepath.FromSlash(k))
		require.NoError(f.t, os.MkdirAll(filepath.Dir(p), 0o755))
		if v == "<dir>" {
			require.NoError(f.t, os.MkdirAll(p, 0o755))
			continue
		}
		require.NoError(f.t, os.WriteFile(p, []byte(v+"\n"), 0o644))
	}
	f.link(filepath.Join(f.paths.Sys, "dev", "block", majmin), dir)
	f.link(filepath.Join(f.paths.Sys, "class", "block", filepath.Base(dir)), dir)
	return dir
}

// slave links dir/slaves/<name of target> to target.
func (f *sysFixture) slave(dir, target string) {
	f.t.Helper()
	require.NoError(f.t, os.MkdirAll(filepath.Join(dir, "slaves"), 0o755))
	f.link(filepath.Join(dir, "slaves", filepath.Base(target)), target)
}

// link makes a relative symlink at at pointing to target.
func (f *sysFixture) link(at, target string) {
	f.t.Helper()
	rel, err := filepath.Rel(filepath.Dir(at), target)
	require.NoError(f.t, err)
	_ = os.Remove(at)
	require.NoError(f.t, os.Symlink(rel, at))
}

// udev writes udev's database entry for block device majmin.
func (f *sysFixture) udev(majmin string, props map[string]string) {
	f.t.Helper()
	var b strings.Builder
	for k, v := range props {
		b.WriteString("E:" + k + "=" + v + "\n")
	}
	require.NoError(f.t, os.WriteFile(filepath.Join(f.paths.UdevData, "b"+majmin), []byte(b.String()), 0o644))
}

// byUUID adds a by-uuid link named uuid whose target is ../../<name>, as
// udev makes it (the target node itself does not exist here, and the probe
// never looks at it).
func (f *sysFixture) byUUID(uuid, name string) {
	f.t.Helper()
	require.NoError(f.t, os.Symlink("../../"+name, filepath.Join(f.paths.ByUUID, uuid)))
}

// mountinfo writes the mount table.
func (f *sysFixture) mountinfo(lines ...string) {
	f.t.Helper()
	require.NoError(f.t, os.WriteFile(f.paths.MountInfo, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
}
