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
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// filteredOpenat2 is the kernel call under the unit's seccomp filter.
func filteredOpenat2(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }

// TestMain runs the whole package's tests twice: with the kernel's openat2,
// then with openat2 answering ENOSYS to the helper's resolver, which then
// resolves every path with fsx's component walk (what the packaged unit's
// RestrictSUIDSGID filter forces).
func TestMain(m *testing.M) {
	if code := m.Run(); code != 0 {
		os.Exit(code)
	}
	openat2 = fsx.NewOpenat2(filteredOpenat2)
	fmt.Fprintln(os.Stderr, "server: running the whole suite again with openat2 filtered (component walk)")
	os.Exit(m.Run())
}

// withResolver replaces the helper's resolver for the test.
func withResolver(t *testing.T, kernel fsx.Openat2Func) {
	t.Helper()
	prev := openat2
	openat2 = fsx.NewOpenat2(kernel)
	t.Cleanup(func() { openat2 = prev })
}

// resolveOutcome runs the helper's two resolutions under the current
// resolver and reports their results as text: the pool's mount point, then
// each target beneath it.
func resolveOutcome(t *testing.T, pool string, rels []string) []string {
	t.Helper()
	var out []string
	pfd, err := openPool(pool)
	if err != nil {
		return []string{err.Error()}
	}
	defer func() { _ = unix.Close(pfd) }()
	f := &fsRole{ops: realFSOps()}
	for _, rel := range rels {
		fd, st, err := f.openPath(pfd, rel)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		_ = unix.Close(fd)
		out = append(out, fmt.Sprintf("%s: ok type=%o ino=%d", rel, st.Mode&unix.S_IFMT, st.Ino))
	}
	return out
}

// TestFSResolvesTheSameWithTheWalk: the helper's two call sites (the pool's
// mount point from "/" and a target beneath the pool) give the same results
// whether the kernel's openat2 or the walk resolves them.
func TestFSResolvesTheSameWithTheWalk(t *testing.T) {
	base := t.TempDir()
	pool := filepath.Join(base, "pool")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(pool, "vms", "1", "b"), outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for p, c := range map[string]string{
		filepath.Join(pool, "vms", "1", "b", "disk"): "d",
		filepath.Join(outside, "secret"):             "s",
		filepath.Join(pool, "marker"):                "m",
	} {
		if err := os.WriteFile(p, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		filepath.Join(pool, "link"):               "marker",
		filepath.Join(pool, "dirlink"):            "vms",
		filepath.Join(pool, "vms", "1", "out"):    outside,
		filepath.Join(base, "poollink"):           pool,
		filepath.Join(pool, "vms", "1", "b", "x"): "../../../../outside/secret",
	}
	for l, target := range links {
		if err := os.Symlink(target, l); err != nil {
			t.Fatal(err)
		}
	}
	rels := []string{
		"marker", "vms/1/b/disk", "vms/1", ".", "link", "dirlink/1", "vms/1/out/secret", "vms/1/b/x",
		"../outside/secret", "vms/../marker", "/etc/passwd", "missing", "vms/1/b/disk/x", "vms//1", "",
	}
	pools := []string{pool, filepath.Join(base, "poollink"), filepath.Join(pool, "marker"), filepath.Join(base, "nope")}

	for _, p := range pools {
		withResolver(t, unix.Openat2)
		want := resolveOutcome(t, p, rels)
		withResolver(t, filteredOpenat2)
		got := resolveOutcome(t, p, rels)
		if len(want) != len(got) {
			t.Fatalf("%s: %d results with the kernel, %d with the walk", p, len(want), len(got))
		}
		for i := range want {
			// The walk refuses, before any system call, what is not a plain
			// relative path. Two of the paths here the kernel accepts
			// because they stay beneath the pool; the helper never gets
			// them (every target passes the verb's grammar first).
			if want[i] != got[i] && rels[i] != "vms/../marker" && rels[i] != "vms//1" {
				t.Errorf("%s %q: kernel %q, walk %q", p, rels[i], want[i], got[i])
			}
		}
	}
}
