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

package helper

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/helper/helpertest"
)

// launcherHelper is fakeHelper with the launcher stand-in as its spawn.
type launcherHelper struct {
	*fakeHelper
	spawn func(r client.SpawnRequest) (chan int32, error)
}

func (l *launcherHelper) Spawn(_ context.Context, r client.SpawnRequest) (client.Started, error) {
	l.ev.add("spawn")
	exit, err := l.spawn(r)
	if err != nil {
		return client.Started{}, err
	}
	l.exit = exit
	return client.Started{PID: 1, SlotUID: slotUID, PidFD: -1}, nil
}

// TestRunQemuImgEndToEnd: the runner, with a stand-in helper that spawns the
// launcher's test build, converts a qcow2 image with the static qemu-img
// under the qemu-img-convert profile's filter and Landlock rules, through
// the slot ACL lifecycle, and returns the files to agent-only access. It
// runs when the launcher test build with the static qemu-img is present
// (make verify-qemu-img test-launcher), and skips otherwise.
func TestRunQemuImgEndToEnd(t *testing.T) {
	dir := helpertest.LauncherDir(t)
	q := helpertest.QemuImg(dir)
	hs := newHarness(t)
	work := t.TempDir()
	raw, qcow2 := filepath.Join(work, "in.raw"), filepath.Join(work, "src.qcow2")
	data := make([]byte, 4<<20)
	if _, err := rand.Read(data[:3<<20]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(raw, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(q, "convert", "-q", "-f", "raw", "-O", "qcow2", raw, qcow2).CombinedOutput(); err != nil { // #nosec G204 -- the test build's qemu-img
		t.Fatalf("make the source: %v\n%s", err, out)
	}
	if err := os.Chmod(qcow2, 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(qcow2) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	outPath := filepath.Join(work, "out.raw")
	out, err := os.OpenFile(outPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := out.Truncate(int64(len(data))); err != nil {
		t.Fatal(err)
	}
	hs.vmm.files = []string{qcow2, outPath}
	lh := &launcherHelper{fakeHelper: hs.h, spawn: helpertest.LauncherSpawn(t, dir)}
	r, err := newRunner(lh, hs0Gate, hs.r.fence, osFileOps())
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(context.Background(), Request{OpID: [16]byte{0xe2, 0xe}, Pool: testGatePool, Workload: QemuImgConvert, Format: "qcow2",
		Source: src, Output: out, OutputSize: uint64(len(data))})
	if err != nil {
		t.Fatalf("%v\nstderr:\n%s", err, res.Stderr)
	}
	got, err := os.ReadFile(outPath) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("the converted output differs from the source's data")
	}
	assertAgentOnly(t, src)
	assertAgentOnly(t, out)
	if hs.ev.index("kill revoked") < 0 {
		t.Errorf("events %v: the leaf released before the ACLs were removed", hs.ev.list())
	}

	// The same through info: qemu-img's JSON on stdout.
	res, err = r.Run(context.Background(), Request{OpID: [16]byte{0xe2, 0xf}, Pool: testGatePool, Workload: QemuImgInfo, Format: "qcow2", Source: src})
	if err != nil || !bytes.Contains(res.Stdout, []byte(`"virtual-size": 4194304`)) {
		t.Fatalf("info: %v\nstdout:\n%s\nstderr:\n%s", err, res.Stdout, res.Stderr)
	}
	assertAgentOnly(t, src)
}
