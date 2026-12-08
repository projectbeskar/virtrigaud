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

package artefact

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// seg is one program header of a synthetic ELF; dyn, for PT_DYNAMIC, are its
// (tag, value) entries.
type seg struct {
	typ elf.ProgType
	dyn [][2]uint64
}

// synthELF builds a minimal 64-bit little-endian x86-64 ELF with the given
// program headers (no sections).
func synthELF(typ elf.Type, machine elf.Machine, segs ...seg) []byte {
	const ehsize, phentsize = 64, 56
	le := binary.LittleEndian
	data := &bytes.Buffer{}
	dataOff := uint64(ehsize + phentsize*len(segs))
	ph := &bytes.Buffer{}
	for _, s := range segs {
		var payload []byte
		for _, d := range s.dyn {
			payload = le.AppendUint64(payload, d[0])
			payload = le.AppendUint64(payload, d[1])
		}
		if s.typ == elf.PT_INTERP {
			payload = []byte("/lib/ld-musl-x86_64.so.1\x00")
		}
		off := dataOff + uint64(data.Len())
		data.Write(payload)
		h := make([]byte, phentsize)
		le.PutUint32(h[0:], uint32(s.typ))
		le.PutUint32(h[4:], 4)
		le.PutUint64(h[8:], off)
		le.PutUint64(h[16:], off)
		le.PutUint64(h[24:], off)
		le.PutUint64(h[32:], uint64(len(payload)))
		le.PutUint64(h[40:], uint64(len(payload)))
		le.PutUint64(h[48:], 8)
		ph.Write(h)
	}
	e := make([]byte, ehsize)
	copy(e, "\x7fELF")
	e[4], e[5], e[6] = byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)
	le.PutUint16(e[16:], uint16(typ))
	le.PutUint16(e[18:], uint16(machine))
	le.PutUint32(e[20:], uint32(elf.EV_CURRENT))
	le.PutUint64(e[32:], ehsize)
	le.PutUint16(e[52:], ehsize)
	le.PutUint16(e[54:], phentsize)
	le.PutUint16(e[56:], uint16(len(segs)))
	return append(append(e, ph.Bytes()...), data.Bytes()...)
}

var (
	staticExec = synthELF(elf.ET_EXEC, elf.EM_X86_64, seg{typ: elf.PT_LOAD})
	staticPIE  = synthELF(elf.ET_DYN, elf.EM_X86_64, seg{typ: elf.PT_LOAD},
		seg{typ: elf.PT_DYNAMIC, dyn: [][2]uint64{{uint64(elf.DT_HASH), 0x200}, {uint64(elf.DT_STRTAB), 0x300}, {0, 0}}})
	withInterp = synthELF(elf.ET_DYN, elf.EM_X86_64, seg{typ: elf.PT_INTERP}, seg{typ: elf.PT_LOAD})
	withNeeded = synthELF(elf.ET_DYN, elf.EM_X86_64, seg{typ: elf.PT_LOAD},
		seg{typ: elf.PT_DYNAMIC, dyn: [][2]uint64{{uint64(elf.DT_HASH), 0x200}, {uint64(elf.DT_NEEDED), 1}, {0, 0}}})
	neededAfterNull = synthELF(elf.ET_DYN, elf.EM_X86_64, seg{typ: elf.PT_LOAD},
		seg{typ: elf.PT_DYNAMIC, dyn: [][2]uint64{{0, 0}, {uint64(elf.DT_NEEDED), 1}}})
	otherMachine = synthELF(elf.ET_EXEC, elf.EM_AARCH64, seg{typ: elf.PT_LOAD})
)

// TestCheckStaticELF: a static executable and a static PIE pass; an
// interpreter or a NEEDED entry is a dynamic ELF; anything but a 64-bit
// x86-64 ELF is refused.
func TestCheckStaticELF(t *testing.T) {
	for _, c := range []struct {
		name string
		b    []byte
		want error
	}{
		{"static executable", staticExec, nil},
		{"static PIE", staticPIE, nil},
		{"entries after DT_NULL are not read", neededAfterNull, nil},
		{"interpreter", withInterp, ErrDynamic},
		{"NEEDED", withNeeded, ErrDynamic},
		{"other machine", otherMachine, ErrNotELF},
		{"not an ELF", []byte("#!/bin/sh\nexit 0\n"), ErrNotELF},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := CheckStaticELF(bytes.NewReader(c.b))
			if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

// TestCheckStaticELFHostBinary: a dynamically linked binary of the host
// (any of the usual ones that is dynamic) is refused.
func TestCheckStaticELFHostBinary(t *testing.T) {
	for _, p := range []string{"/bin/true", "/usr/bin/true", "/bin/sh"} {
		f, err := os.Open(p) // #nosec G304 -- a fixed host path
		if err != nil {
			continue
		}
		ef, err := elf.NewFile(f)
		dynamic := false
		if err == nil {
			for _, pr := range ef.Progs {
				dynamic = dynamic || pr.Type == elf.PT_INTERP
			}
		}
		if !dynamic {
			_ = f.Close()
			continue
		}
		err = CheckStaticELF(f)
		_ = f.Close()
		if !errors.Is(err, ErrDynamic) {
			t.Fatalf("%s: %v, want ErrDynamic", p, err)
		}
		return
	}
	t.Skip("no dynamically linked host binary found")
}

// writeArtefact writes b at mode and returns its path.
func writeArtefact(t *testing.T, b []byte, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "qemu-img")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestCheckStaticPIE: a static PIE passes; a static executable that is not
// position-independent and a dynamic ELF are refused.
func TestCheckStaticPIE(t *testing.T) {
	if err := CheckStaticPIE(bytes.NewReader(staticPIE)); err != nil {
		t.Fatal(err)
	}
	if err := CheckStaticPIE(bytes.NewReader(staticExec)); !errors.Is(err, ErrNotPIE) {
		t.Errorf("static ET_EXEC: %v", err)
	}
	if err := CheckStaticPIE(bytes.NewReader(withInterp)); !errors.Is(err, ErrDynamic) {
		t.Errorf("dynamic: %v", err)
	}
}

// TestCheck: the artefact check passes a static PIE at mode 0711 with the
// manifest's digest, and refuses a dynamic ELF, a static ELF that is not a
// PIE, another mode, another digest, a manifest whose file digest is not the
// artefact's, and a symlink.
func TestCheck(t *testing.T) {
	good := writeArtefact(t, staticPIE, WorkloadMode)
	m := NewManifest("qemu-img", profile.QemuImgVersion, "qemu-img-x", "qemu-img", sha256.Sum256(staticPIE))
	if err := Check(good, m, "qemu-img"); err != nil {
		t.Fatal(err)
	}
	dyn := writeArtefact(t, withNeeded, WorkloadMode)
	if err := Check(dyn, NewManifest("qemu-img", "1", "x", "qemu-img", sha256.Sum256(withNeeded)), "qemu-img"); !errors.Is(err, ErrDynamic) {
		t.Errorf("dynamic: %v", err)
	}
	for _, mode := range []os.FileMode{0o755, 0o700, os.ModeSetuid | 0o711} {
		p := writeArtefact(t, staticPIE, mode)
		if err := Check(p, m, "qemu-img"); !errors.Is(err, ErrMode) {
			t.Errorf("mode %v: %v", mode, err)
		}
	}
	exec := writeArtefact(t, staticExec, WorkloadMode)
	if err := Check(exec, NewManifest("qemu-img", "1", "x", "qemu-img", sha256.Sum256(staticExec)), "qemu-img"); !errors.Is(err, ErrNotPIE) {
		t.Errorf("static ET_EXEC: %v", err)
	}
	if err := Check(good, NewManifest("qemu-img", "1", "x", "qemu-img", sha256.Sum256(staticExec)), "qemu-img"); !errors.Is(err, ErrDigest) {
		t.Errorf("digest: %v", err)
	}
	bad := m
	bad.Files = map[string]string{"qemu-img": NewManifest("q", "1", "x", "q", sha256.Sum256(staticExec)).Artifact.SHA256}
	if err := Check(good, bad, "qemu-img"); !errors.Is(err, ErrManifest) {
		t.Errorf("file digest unlike the artefact's: %v", err)
	}
	if err := Check(good, m, "other"); !errors.Is(err, ErrManifest) {
		t.Errorf("unknown file: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if err := Check(link, m, "qemu-img"); err == nil {
		t.Error("a symlink was followed")
	}
}

// TestManifestRoundTrip: the manifest marshals in the host-components shape
// and parses back strictly.
func TestManifestRoundTrip(t *testing.T) {
	m := NewManifest("qemu-img", profile.QemuImgVersion, "qemu-img-"+profile.QemuImgVersion+"-x86_64-static", "qemu-img", sha256.Sum256(staticPIE))
	b, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"schemaVersion": 1`, `"component": "qemu-img"`, `"source": "` + Source + `"`, `"sha256": "sha256:`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("manifest lacks %s:\n%s", key, b)
		}
	}
	got, err := ParseManifest(b)
	if err != nil {
		t.Fatal(err)
	}
	if got.Artifact != m.Artifact || got.Files["qemu-img"] != m.Files["qemu-img"] {
		t.Fatalf("round trip: %+v", got)
	}
	for _, bad := range []string{
		strings.Replace(string(b), `"source"`, `"extra": 1, "source"`, 1),
		string(b) + "{}",
		strings.Replace(string(b), `"schemaVersion": 1`, `"schemaVersion": 2`, 1),
	} {
		if _, err := ParseManifest([]byte(bad)); !errors.Is(err, ErrManifest) {
			t.Errorf("accepted %q: %v", bad, err)
		}
	}
}

// TestBuildScriptVersion: the build script builds the version the profiles
// run, and installs it mode 0711.
func TestBuildScriptVersion(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "hack", "qemu-img-static.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^QEMU_VERSION="([^"]+)"$`).FindSubmatch(b)
	if m == nil || string(m[1]) != profile.QemuImgVersion {
		t.Fatalf("hack/qemu-img-static.sh builds %q, the profiles run %q", m, profile.QemuImgVersion)
	}
	if !strings.Contains(string(b), `install -m 0711 "${WORK}/out/qemu-img" "${ARTEFACT}"`) {
		t.Fatal("the build script does not install the artefact mode 0711")
	}
	for _, want := range []string{"--static", "--enable-pie"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("the build script does not configure qemu with %s", want)
		}
	}
}
