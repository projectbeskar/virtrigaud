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

package fshelper

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsverb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// fakeHelper records the helper calls.
type fakeHelper struct {
	relabels []client.Target
	keys     []label.Key
	sets     []client.Target
	clears   []client.Target
	err      error
}

func (f *fakeHelper) Relabel(_ context.Context, t client.Target, k label.Key) error {
	f.relabels, f.keys = append(f.relabels, t), append(f.keys, k)
	return f.err
}

func (f *fakeHelper) SetProjectQuota(_ context.Context, t client.Target, _ uint32, _ uint64) error {
	f.sets = append(f.sets, t)
	return f.err
}

func (f *fakeHelper) ClearProjectQuota(_ context.Context, t client.Target, _ uint32) error {
	f.clears = append(f.clears, t)
	return f.err
}

func testMap() label.Map {
	return label.Map{User: "system_u", Role: "object_r", Sensitivity: "s0", VMImage: "vrtg_vm_image_t", VMDir: "vrtg_vm_dir_t", CatMax: 1023}
}

// pool opens a temporary pool with a staged directory and file.
func pool(t *testing.T) (dir string, d, f *fsx.File) {
	t.Helper()
	dir = t.TempDir()
	r, err := fsx.OpenRoot(dir, fsx.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	root, err := r.Dir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	d, err = root.Mkdir("stg", 0o700)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	f, err = d.CreateFile("disk.raw.part", 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return dir, d, f
}

// TestTargetOf: the helper's target carries the pool and path given and
// the inode's identity read on the agent's own descriptor.
func TestTargetOf(t *testing.T) {
	dir, d, f := pool(t)
	for _, c := range []struct {
		file *fsx.File
		rel  string
		kind uint32
	}{{d, "stg", fsverb.KindDir}, {f, "stg/disk.raw.part", fsverb.KindFile}} {
		got, err := TargetOf(c.file, fsx.Location{Pool: "p", Rel: c.rel})
		if errors.Is(err, fsx.ErrNoBtime) {
			t.Skip("the test filesystem reports no birth time")
		}
		if err != nil {
			t.Fatal(err)
		}
		var st unix.Statx_t
		if err := unix.Statx(unix.AT_FDCWD, filepath.Join(dir, c.rel), unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st); err != nil {
			t.Fatal(err)
		}
		want := client.Target{Pool: "p", Rel: c.rel, Dev: unix.Mkdev(st.Dev_major, st.Dev_minor), Ino: st.Ino,
			BtimeNs: st.Btime.Sec*1_000_000_000 + int64(st.Btime.Nsec), Kind: c.kind}
		if got != want {
			t.Errorf("TargetOf(%s) = %+v, want %+v", c.rel, got, want)
		}
	}
}

// TestLabelerAppliesThroughHelperAndVerifies: Apply sends the helper the
// target and the structured key (never a string), then checks the label on
// the agent's own descriptor, so a helper that answered OK without the
// label taking effect is not believed. An unconfigured map or an invalid
// key never reaches the helper.
func TestLabelerAppliesThroughHelperAndVerifies(t *testing.T) {
	_, _, f := pool(t)
	h := &fakeHelper{}
	l := &Labeler{Helper: h, Map: testMap()}
	k := label.Key{Type: label.TypeVMImage, C1: 3, C2: 4}
	at := fsx.Location{Pool: "p", Rel: "stg/disk.raw.part"}
	err := l.Apply(context.Background(), f, at, k)
	if len(h.relabels) != 1 || h.keys[0] != k || h.relabels[0].Rel != at.Rel || h.relabels[0].Kind != fsverb.KindFile {
		t.Fatalf("helper calls %+v %+v", h.relabels, h.keys)
	}
	// The fake helper set nothing, so the label on the descriptor is not
	// the requested one.
	if err == nil {
		t.Fatal("Apply believed a helper whose label is not on the inode")
	}
	if err := l.Verify(f, k); err == nil {
		t.Error("Verify accepted an inode without the label")
	}
	h.err = errors.New("refused")
	if err := l.Apply(context.Background(), f, at, k); !errors.Is(err, h.err) {
		t.Errorf("a helper refusal: %v", err)
	}
	n := len(h.relabels)
	if err := (&Labeler{Helper: h}).Apply(context.Background(), f, at, k); !errors.Is(err, label.ErrUnconfigured) {
		t.Errorf("unconfigured map: %v", err)
	}
	if err := l.Apply(context.Background(), f, at, label.Key{Type: label.TypeVMImage, C1: 4, C2: 3}); !errors.Is(err, label.ErrInvalid) {
		t.Errorf("unordered key: %v", err)
	}
	if len(h.relabels) != n {
		t.Error("an invalid request reached the helper")
	}
}

// TestQuotaTargets: the quota calls name the directory for the helper.
func TestQuotaTargets(t *testing.T) {
	_, d, f := pool(t)
	h := &fakeHelper{}
	q := Quota{Helper: h}
	at := fsx.Location{Pool: "p", Rel: "stg"}
	if err := q.Set(context.Background(), d, at, 1005, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := q.Clear(context.Background(), d, at, 1005); err != nil {
		t.Fatal(err)
	}
	if len(h.sets) != 1 || len(h.clears) != 1 || h.sets[0].Kind != fsverb.KindDir || h.clears[0] != h.sets[0] {
		t.Errorf("helper calls %+v %+v", h.sets, h.clears)
	}
	if err := q.Set(context.Background(), f, fsx.Location{Pool: "p", Rel: "stg/disk.raw.part"}, 1005, 1); err != nil {
		t.Fatal(err) // the helper, not the agent, refuses a file
	}
}
