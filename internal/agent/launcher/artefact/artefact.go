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

// Package artefact checks and describes a workload artefact the launcher
// runs (development builds only, through its users and hack/
// qemu-img-static.sh and hack/cloud-hypervisor-static.sh): the statically
// linked qemu-img, the static Cloud Hypervisor release binary, and the
// firmware the launcher hands it (a data file: CheckFirmware).
//
// The launcher pins a workload by the SHA-256 of the file it executes, so
// the pin covers all code that runs only when the file is a static ELF: a
// dynamic one would have the kernel map an interpreter by path, and the
// interpreter open libraries by path, none of them under the pin. Check
// therefore refuses an ELF with an interpreter (PT_INTERP) or any NEEDED
// entry in its dynamic segment; a static PIE (a dynamic segment for its
// self-relocation, nothing needed) passes. Check further requires a static
// PIE (ET_DYN), which is how the artefact is built, so that its code loads
// at a random address. It also requires mode 0711, the
// mode the launcher's workload verification requires: no group or other
// write, and not readable by the slot uid, which makes the kernel mark the
// workload non-dumpable at exec.
//
// The manifest is the host-components manifest the per-host agent's
// inventory reads (schema 1: component, version, source, artifact, files),
// so the same file that pins the artefact's digest for the build also
// declares it on a host.
package artefact

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// WorkloadMode is the mode a workload artefact is installed with.
const WorkloadMode os.FileMode = 0o711

// FirmwareMode is the mode a firmware artefact is installed with: the
// launcher requires an asset readable by the workload's uid and writable by
// root only.
const FirmwareMode os.FileMode = 0o644

// ManifestSchemaVersion is the host-components manifest schema.
const ManifestSchemaVersion = 1

// Source is the manifest source of an artefact this repository builds.
const Source = "virtrigaud-build"

// SourceUpstream is the manifest source of an upstream release the
// repository pins by digest.
const SourceUpstream = "upstream-release"

// digestPrefix starts a manifest digest.
const digestPrefix = "sha256:"

// maxArtefactBytes bounds the file Verify hashes.
const maxArtefactBytes = 256 << 20

// Refusals.
var (
	// ErrNotELF: the file is not a 64-bit x86-64 ELF executable.
	ErrNotELF = errors.New("not a 64-bit x86-64 ELF executable")
	// ErrDynamic: the ELF names an interpreter or needs a shared library.
	ErrDynamic = errors.New("a dynamically linked ELF (interpreter or NEEDED entry)")
	// ErrNotPIE: a static ELF that is not position-independent (ET_EXEC).
	ErrNotPIE = errors.New("a static ELF that is not a static PIE")
	// ErrMode: the file's mode is not WorkloadMode (FirmwareMode for a
	// firmware).
	ErrMode = errors.New("the artefact's mode is not the one it is installed with")
	// ErrPin: the file is not the release the repository pins.
	ErrPin = errors.New("the artefact's SHA-256 is not the pinned release's")
	// ErrDigest: the file's SHA-256 is not the manifest's.
	ErrDigest = errors.New("the artefact's SHA-256 is not the manifest's")
	// ErrManifest: the manifest is malformed or names something else.
	ErrManifest = errors.New("a malformed artefact manifest")
)

// dtNeeded is DT_NEEDED.
const dtNeeded = 1

// CheckStaticELF refuses anything but a static 64-bit x86-64 ELF
// executable: no PT_INTERP segment and, when it has a dynamic segment (a
// static PIE), no DT_NEEDED entry in it.
func CheckStaticELF(r io.ReaderAt) error {
	f, err := elf.NewFile(r)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotELF, err)
	}
	defer func() { _ = f.Close() }()
	if f.Class != elf.ELFCLASS64 || f.Machine != elf.EM_X86_64 || (f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) {
		return fmt.Errorf("%w: class %v, machine %v, type %v", ErrNotELF, f.Class, f.Machine, f.Type)
	}
	for _, p := range f.Progs {
		switch p.Type {
		case elf.PT_INTERP:
			return fmt.Errorf("%w: PT_INTERP", ErrDynamic)
		case elf.PT_DYNAMIC:
			if err := checkDynamic(p, f.ByteOrder); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkDynamic refuses a dynamic segment with a DT_NEEDED entry.
func checkDynamic(p *elf.Prog, bo binary.ByteOrder) error {
	if p.Filesz > 1<<20 || p.Filesz%16 != 0 {
		return fmt.Errorf("%w: a dynamic segment of %d bytes", ErrNotELF, p.Filesz)
	}
	b := make([]byte, p.Filesz)
	if _, err := p.ReadAt(b, 0); err != nil {
		return fmt.Errorf("%w: read the dynamic segment: %w", ErrNotELF, err)
	}
	for off := 0; off+16 <= len(b); off += 16 {
		tag := bo.Uint64(b[off:])
		if tag == 0 { // DT_NULL ends the table
			return nil
		}
		if tag == dtNeeded {
			return fmt.Errorf("%w: DT_NEEDED", ErrDynamic)
		}
	}
	return nil
}

// ManifestArtifact is the manifest's artifact object.
type ManifestArtifact struct {
	// Name is the artefact's name.
	Name string `json:"name"`
	// SHA256 is "sha256:<hex>".
	SHA256 string `json:"sha256"`
}

// Manifest is a host-components manifest (schema 1) for one artefact.
type Manifest struct {
	// SchemaVersion is ManifestSchemaVersion.
	SchemaVersion int `json:"schemaVersion"`
	// Component is the inventory catalog component.
	Component string `json:"component"`
	// Version is the component's version.
	Version string `json:"version"`
	// Source names where the component comes from.
	Source string `json:"source"`
	// Artifact names the artefact and its digest.
	Artifact ManifestArtifact `json:"artifact"`
	// Files are the catalog files' digests by file name.
	Files map[string]string `json:"files"`
}

// NewManifest describes a single-file artefact: the file's digest is both
// the artefact's and the catalog file's.
func NewManifest(component, version, artifactName, fileName string, sum [sha256.Size]byte) Manifest {
	d := digestPrefix + hex.EncodeToString(sum[:])
	return Manifest{
		SchemaVersion: ManifestSchemaVersion, Component: component, Version: version, Source: Source,
		Artifact: ManifestArtifact{Name: artifactName, SHA256: d},
		Files:    map[string]string{fileName: d},
	}
}

// Marshal renders the manifest as the file a host installs.
func (m Manifest) Marshal() ([]byte, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// ParseManifest reads a manifest strictly (no unknown field, no trailing
// data).
func ParseManifest(b []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("%w: %w", ErrManifest, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Manifest{}, fmt.Errorf("%w: trailing data", ErrManifest)
	}
	if m.SchemaVersion != ManifestSchemaVersion || m.Component == "" || m.Version == "" {
		return Manifest{}, fmt.Errorf("%w: schema %d, component %q, version %q", ErrManifest, m.SchemaVersion, m.Component, m.Version)
	}
	return m, nil
}

// FileDigest returns the digest the manifest declares for a file, which
// must equal the artefact's own.
func (m Manifest) FileDigest(fileName string) ([sha256.Size]byte, error) {
	var out [sha256.Size]byte
	d, ok := m.Files[fileName]
	if !ok || d != m.Artifact.SHA256 || !strings.HasPrefix(d, digestPrefix) {
		return out, fmt.Errorf("%w: no digest of %q equal to the artefact's", ErrManifest, fileName)
	}
	b, err := hex.DecodeString(strings.TrimPrefix(d, digestPrefix))
	if err != nil || len(b) != sha256.Size {
		return out, fmt.Errorf("%w: digest %q", ErrManifest, d)
	}
	copy(out[:], b)
	return out, nil
}

// Hash opens path without following a final symlink, requires a regular
// file and returns its SHA-256 and the open file's mode.
func Hash(path string) ([sha256.Size]byte, os.FileMode, error) {
	f, err := openNoFollow(path)
	if err != nil {
		return [sha256.Size]byte{}, 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	return hashFile(f, path)
}

// hashFile requires f to be a regular file and returns the SHA-256 of its
// contents read from offset 0, and its mode.
func hashFile(f *os.File, path string) ([sha256.Size]byte, os.FileMode, error) {
	var sum [sha256.Size]byte
	st, err := f.Stat()
	if err != nil {
		return sum, 0, fmt.Errorf("stat %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return sum, 0, fmt.Errorf("%s is not a regular file", path)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(io.NewSectionReader(f, 0, maxArtefactBytes+1), maxArtefactBytes+1))
	if err != nil {
		return sum, 0, fmt.Errorf("hash %s: %w", path, err)
	}
	if n > maxArtefactBytes {
		return sum, 0, fmt.Errorf("%s is larger than %d bytes", path, maxArtefactBytes)
	}
	copy(sum[:], h.Sum(nil))
	return sum, st.Mode(), nil
}

// CheckStaticPIE refuses anything but a static PIE: CheckStaticELF, and
// type ET_DYN.
func CheckStaticPIE(r io.ReaderAt) error {
	if err := CheckStaticELF(r); err != nil {
		return err
	}
	f, err := elf.NewFile(r)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotELF, err)
	}
	defer func() { _ = f.Close() }()
	if f.Type != elf.ET_DYN {
		return fmt.Errorf("%w: type %v", ErrNotPIE, f.Type)
	}
	return nil
}

// Check is the artefact check of one file against its manifest: a static
// PIE, mode 0711, and the SHA-256 the manifest declares for fileName.
func Check(path string, m Manifest, fileName string) error {
	want, err := m.FileDigest(fileName)
	if err != nil {
		return err
	}
	f, err := openNoFollow(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if err := CheckStaticPIE(f); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	// The digest is of the same open file the ELF check read, so a swap of
	// the path between the two cannot pin an unchecked file.
	sum, mode, err := hashFile(f, path)
	if err != nil {
		return err
	}
	if mode.Perm() != WorkloadMode || mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return fmt.Errorf("%w: %s is %v", ErrMode, path, mode)
	}
	if sum != want {
		return fmt.Errorf("%w: %s is %x, the manifest says %x", ErrDigest, path, sum, want)
	}
	return nil
}

// CheckFirmware is the artefact check of a firmware file against its
// manifest: a regular file (never an ELF check: it is data the VMM loads),
// mode 0644, and the SHA-256 the manifest declares for fileName.
func CheckFirmware(path string, m Manifest, fileName string) error {
	want, err := m.FileDigest(fileName)
	if err != nil {
		return err
	}
	sum, mode, err := Hash(path)
	if err != nil {
		return err
	}
	if mode.Perm() != FirmwareMode || mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return fmt.Errorf("%w: %s is %v", ErrMode, path, mode)
	}
	if sum != want {
		return fmt.Errorf("%w: %s is %x, the manifest says %x", ErrDigest, path, sum, want)
	}
	return nil
}

// CheckPin refuses a file whose SHA-256 is not pin (hex): an upstream
// release the repository pins rather than builds.
func CheckPin(path, pin string) error {
	sum, _, err := Hash(path)
	if err != nil {
		return err
	}
	if hex.EncodeToString(sum[:]) != pin {
		return fmt.Errorf("%w: %s is %x, the pin is %s", ErrPin, path, sum, pin)
	}
	return nil
}
