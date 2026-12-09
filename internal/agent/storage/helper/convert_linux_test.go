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
	"errors"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// plainInfo is qemu-img 10.1's description of a plain 4 MiB qcow2 image.
const plainInfo = `{
    "children": [
        {
            "name": "file",
            "info": {
                "children": [
                ],
                "virtual-size": 197120,
                "filename": "/proc/self/fd/3",
                "format": "file",
                "actual-size": 200704,
                "format-specific": {
                    "type": "file",
                    "data": {
                    }
                },
                "dirty-flag": false
            }
        }
    ],
    "virtual-size": 4194304,
    "filename": "/proc/self/fd/3",
    "cluster-size": 65536,
    "format": "qcow2",
    "actual-size": 200704,
    "format-specific": {
        "type": "qcow2",
        "data": {
            "compat": "1.1",
            "compression-type": "zlib",
            "lazy-refcounts": false,
            "refcount-bits": 16,
            "corrupt": false,
            "extended-l2": false
        }
    },
    "dirty-flag": false
}`

// TestParseInfo: a plain qcow2 description gives its virtual and cluster
// sizes; anything else is refused (ErrInfoRefused).
func TestParseInfo(t *testing.T) {
	info, err := ParseInfo([]byte(plainInfo), 0)
	if err != nil || info.VirtualSize != 4<<20 || info.ClusterSize != 64<<10 {
		t.Fatalf("plain image: %+v %v", info, err)
	}
	with := func(old, repl string) string {
		if !strings.Contains(plainInfo, old) {
			t.Fatalf("the sample has no %q", old)
		}
		return strings.Replace(plainInfo, old, repl, 1)
	}
	refused := map[string]string{
		"backing file": with(`"dirty-flag": false
}`, `"dirty-flag": false, "backing-filename": "base.raw"
}`),
		"full backing file":   with(`"format": "qcow2",`, `"format": "qcow2", "full-backing-filename": "x",`),
		"backing format only": with(`"format": "qcow2",`, `"format": "qcow2", "backing-filename-format": "raw",`),
		"data file":           with(`"corrupt": false,`, `"data-file": "d.raw", "data-file-raw": false, "corrupt": false,`),
		"data file raw":       with(`"corrupt": false,`, `"data-file-raw": true, "corrupt": false,`),
		"encrypt":             with(`"corrupt": false,`, `"encrypt": {"format": "luks"}, "corrupt": false,`),
		"encrypted":           with(`"format": "qcow2",`, `"format": "qcow2", "encrypted": true,`),
		"corrupt":             with(`"corrupt": false,`, `"corrupt": true,`),
		"dirty": with(`"dirty-flag": false
}`, `"dirty-flag": true
}`),
		"raw format":         with(`"format": "qcow2",`, `"format": "raw",`),
		"not qcow2 specific": with(`"type": "qcow2",`, `"type": "luks",`),
		"cluster size 0":     with(`"cluster-size": 65536,`, `"cluster-size": 0,`),
		"cluster size odd":   with(`"cluster-size": 65536,`, `"cluster-size": 65537,`),
		"cluster size 4 MiB": with(`"cluster-size": 65536,`, `"cluster-size": 4194304,`),
		"no cluster size":    with(`"cluster-size": 65536,`, ``),
		"virtual size 0":     with(`"virtual-size": 4194304,`, `"virtual-size": 0,`),
		"no virtual size":    with(`"virtual-size": 4194304,`, ``),
		"negative size":      with(`"virtual-size": 4194304,`, `"virtual-size": -1,`),
		"over the cap":       with(`"virtual-size": 4194304,`, `"virtual-size": 2199023255553,`),
		"Backing-filename":   with(`"format": "qcow2",`, `"format": "qcow2", "Backing-filename": "base.raw",`),
		"FULL-BACKING":       with(`"format": "qcow2",`, `"format": "qcow2", "FULL-BACKING-FILENAME": "x",`),
		"Data-File":          with(`"corrupt": false,`, `"Data-File": "d.raw", "corrupt": false,`),
		"Encrypt":            with(`"corrupt": false,`, `"Encrypt": {}, "corrupt": false,`),
		"Format only":        with(`"format": "qcow2",`, `"Format": "qcow2",`),
		"Virtual-Size only":  with(`"virtual-size": 4194304,`, `"Virtual-Size": 4194304,`),
		"Corrupt case":       with(`"corrupt": false,`, `"Corrupt": true, "corrupt": false,`),
		"wrong type":         with(`"cluster-size": 65536,`, `"cluster-size": "65536",`),
		"not an object":      `["qcow2"]`,
		"not JSON":           `virtual-size: 4194304`,
		"empty":              ``,
		"cut at the cap":     plainInfo + strings.Repeat(" ", InfoStdoutCap),
	}
	for name, out := range refused {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseInfo([]byte(out), 0); !errors.Is(err, ErrInfoRefused) {
				t.Fatalf("%v, want ErrInfoRefused", err)
			}
		})
	}
	// The caller's cap (guard convert-virtual-size-cap).
	if _, err := ParseInfo([]byte(plainInfo), 4<<20-1); !errors.Is(err, ErrInfoRefused) {
		t.Errorf("a virtual size above the caller's cap: %v", err)
	}
	if _, err := ParseInfo([]byte(plainInfo), 4<<20); err != nil {
		t.Errorf("a virtual size at the caller's cap: %v", err)
	}
}

// infoWorkload prints out on stdout and exits with code.
func infoWorkload(out string, code int32) workload {
	return func(_ []int, stdout, _ *os.File) int32 {
		_, _ = stdout.WriteString(out)
		return code
	}
}

// TestConverterInfo: the info pre-check runs the info workload on the
// source and returns the parsed virtual size; a description it does not
// accept, a refused header or qemu-img's own refusal (a non-zero exit)
// refuse the image, while a failure of the helper does not.
func TestConverterInfo(t *testing.T) {
	hs := newHarness(t)
	c := &Converter{r: hs.r}
	hs.h.run = infoWorkload(plainInfo, 0)
	size, err := c.Info(context.Background(), [16]byte{9}, testGatePool, hs.src, 0)
	if err != nil || size != 4<<20 {
		t.Fatalf("info: %d %v", size, err)
	}
	if hs.ev.index("spawn") < 0 {
		t.Fatal("the info workload was not spawned")
	}
	assertAgentOnly(t, hs.src)

	hs.h.run = infoWorkload(strings.Replace(plainInfo, `"corrupt": false`, `"corrupt": true`, 1), 0)
	if _, err := c.Info(context.Background(), [16]byte{9}, testGatePool, hs.src, 0); !ImageRefused(err) || !errors.Is(err, ErrInfoRefused) {
		t.Errorf("a corrupt image: %v", err)
	}
	hs.h.run = infoWorkload("", 1)
	if _, err := c.Info(context.Background(), [16]byte{9}, testGatePool, hs.src, 0); !ImageRefused(err) || !errors.Is(err, ErrWorkloadFailed) {
		t.Errorf("qemu-img's own refusal: %v", err)
	}
	hs.h.run = infoWorkload(plainInfo, 0)
	hs.h.spawnErr = errors.New("helper down")
	if _, err := c.Info(context.Background(), [16]byte{9}, testGatePool, hs.src, 0); err == nil || ImageRefused(err) {
		t.Errorf("a helper failure: %v (refused %v)", err, ImageRefused(err))
	}
	hs.h.spawnErr = nil

	if err := os.WriteFile(hs.src.Name(), qcow2Header(3, 0x200, 0), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Info(context.Background(), [16]byte{9}, testGatePool, hs.src, 0); !ImageRefused(err) || !errors.Is(err, ErrSourceRefused) {
		t.Errorf("a backing file in the header: %v", err)
	}
}

// TestConverterConvert: the conversion runs the convert workload into the
// pre-sized output; qemu-img's own refusal refuses the image, an output
// size beyond the profile's range is refused before anything runs.
func TestConverterConvert(t *testing.T) {
	hs := newHarness(t)
	c := &Converter{r: hs.r}
	hs.h.run = convert
	if err := c.Convert(context.Background(), [16]byte{8}, testGatePool, hs.src, hs.out, uint64(len(hs.data))); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(hs.out.Name())
	if err != nil || !bytes.Equal(got, hs.data) {
		t.Fatalf("the output differs (%v)", err)
	}
	assertAgentOnly(t, hs.out)
	hs.h.run = infoWorkload("", 1)
	if err := c.Convert(context.Background(), [16]byte{8}, testGatePool, hs.src, hs.out, uint64(len(hs.data))); !ImageRefused(err) {
		t.Errorf("qemu-img's own refusal: %v", err)
	}
	// A non-zero exit joined with a host fault is the host's failure, not a
	// refusal of the image (guard convert-refusal-sole-error): a size change
	// of the output, and a leaf that could not be released.
	hs.h.run = func(files []int, _, _ *os.File) int32 {
		_ = unix.Ftruncate(files[1], int64(len(hs.data)+4096))
		return 1
	}
	err = c.Convert(context.Background(), [16]byte{8}, testGatePool, hs.src, hs.out, uint64(len(hs.data)+4096))
	if !errors.Is(err, ErrFileChanged) || !errors.Is(err, ErrWorkloadFailed) || ImageRefused(err) {
		t.Errorf("an exit with a size change: %v (refused %v)", err, ImageRefused(err))
	}
	if err := os.Truncate(hs.out.Name(), int64(len(hs.data))); err != nil {
		t.Fatal(err)
	}
	hs.h.run = infoWorkload("", 1)
	hs.vmm.err = errors.New("release failed")
	err = c.Convert(context.Background(), [16]byte{8}, testGatePool, hs.src, hs.out, uint64(len(hs.data)))
	if !errors.Is(err, ErrWorkloadFailed) || ImageRefused(err) {
		t.Errorf("an exit with a leaf release failure: %v (refused %v)", err, ImageRefused(err))
	}
	hs.vmm.err = nil
	n := len(hs.ev.list())
	if err := c.Convert(context.Background(), [16]byte{8}, testGatePool, hs.src, hs.out, 1<<50); !ImageRefused(err) {
		t.Errorf("an output beyond the profile's range: %v", err)
	}
	if len(hs.ev.list()) != n {
		t.Error("an output beyond the profile's range reached the helper")
	}
}

// TestConverterKill: Kill kills the operation's helper leaf through the
// fence (which re-reads the leaf) and then removes it; a failed kill removes
// nothing and is an error.
func TestConverterKill(t *testing.T) {
	hs := newHarness(t)
	c := &Converter{r: hs.r}
	op := [16]byte{0xab, 1}
	if err := c.Kill(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	leaf, _ := layout.HelperLeafName(op[:])
	ev := hs.ev.list()
	if k, r := hs.ev.index("kill"), hs.ev.index("remove"); k < 0 || r < k || !strings.HasSuffix(ev[r], leaf) {
		t.Fatalf("events %v: the leaf is not killed, then removed", ev)
	}
	hs2 := newHarness(t)
	hs2.vmm.err = errors.New("kill failed")
	c2 := &Converter{r: hs2.r}
	if err := c2.Kill(context.Background(), op); err == nil {
		t.Fatal("a failed kill reported success")
	}
	if hs2.ev.index("remove") >= 0 {
		t.Errorf("events %v: a leaf whose kill failed was removed", hs2.ev.list())
	}
}

// TestNewConverterRefusals: a converter needs the helper, a pool gate and
// the real fence.
func TestNewConverterRefusals(t *testing.T) {
	hs := newHarness(t)
	if _, err := NewConverter(hs.h, nil, hs.r.fence); !errors.Is(err, ErrNoGate) {
		t.Errorf("no gate: %v", err)
	}
	if _, err := NewConverter(nil, hs0Gate, hs.r.fence); !errors.Is(err, ErrNoHelper) {
		t.Errorf("no helper: %v", err)
	}
	if _, err := NewConverter(hs.h, hs0Gate, &vmmfence.Scope{}); !errors.Is(err, ErrNoFence) {
		t.Errorf("a fence not built by NewScope: %v", err)
	}
	if c, err := NewConverter(hs.h, hs0Gate, hs.r.fence); err != nil || c == nil {
		t.Errorf("a complete converter: %v", err)
	}
}
