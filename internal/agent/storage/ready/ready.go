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

package ready

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"regexp"
	"slices"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Names, limits and closed value sets of a READY record.
const (
	// FileName is the record's file name in a binding directory.
	FileName = "READY"
	// PartName is the temporary name a record is written under before it is
	// renamed over FileName.
	PartName = "READY.part"
	// Version is the format version this package reads and writes.
	Version = 2
	// MaxSize bounds an encoded record.
	MaxSize = 64 << 10
	// MaxDataDisks bounds the data disks of one binding.
	MaxDataDisks = 64
	// RootName is the root disk's file name.
	RootName = "disk.raw"
	// SeedName is the seed ISO's file name.
	SeedName = "seed.iso"

	// RoleRoot is the role of the root disk.
	RoleRoot = "root"
	// RoleData is the role of a data disk.
	RoleData = "data"
	// RoleSeed is the role of the seed ISO.
	RoleSeed = "seed"

	// CloneReflink says the root disk was cloned from the image with reflinks.
	CloneReflink = "reflink"
	// CloneCopy says the root disk was copied from the image.
	CloneCopy = "copy"

	// FormatRaw is a raw image.
	FormatRaw = "raw"
	// FormatQcow2 is a qcow2 image.
	FormatQcow2 = "qcow2"

	dataPrefix  = "data-"
	dataSuffix  = ".raw"
	digestScope = "sha256:"
	crcLen      = 8
)

// ErrReady reports a record that does not decode, fails its seal, is not in
// canonical form or breaks a field rule.
var ErrReady = errors.New("ready: invalid record")

// ErrVersion reports a record of a version this package does not read. It is
// always wrapped together with ErrReady.
var ErrVersion = errors.New("ready: unsupported version")

var (
	hex32RE   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hex64RE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	vmUIDRE   = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)
	dataNameR = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	crcTable  = crc32.MakeTable(crc32.Castagnoli)
)

// File is one file of a binding.
type File struct {
	// Name is the file name in the binding directory: RootName,
	// "data-<name>.raw" or SeedName.
	Name string
	// Role is RoleRoot, RoleData or RoleSeed.
	Role string
	// Ino is the file's inode number.
	Ino uint64
	// BtimeNS is the file's birth time in nanoseconds since the epoch;
	// positive.
	BtimeNS int64
	// Stamp is the value of the file's stamp attribute:
	// "<binding>/<id of the operation that created the inode>".
	Stamp string
	// SizeMin is the least size of a disk (root and data only).
	SizeMin uint64
	// Size is the exact size of the seed (seed only).
	Size uint64
	// SHA256 is the lower-case hex SHA-256 of the seed (seed only).
	SHA256 string
}

// Image names the image a root disk was made from.
type Image struct {
	// Digest is "sha256:" and 64 hex digits.
	Digest string
	// Format is FormatRaw or FormatQcow2: the SOURCE format of the base
	// image, recorded for audit. The binding's disks are always raw files
	// whatever it says (a qcow2 source was converted, and its bytes are raw
	// and guest-controlled): a VMM or tool must open them explicitly as
	// raw, never as qcow2 and never with format probing.
	Format string
}

// Ready is the content of a READY record.
type Ready struct {
	// PoolUUID is the pool's identifier (32 hex digits).
	PoolUUID string
	// VM is the VM's identifier, as in the binding's path.
	VM string
	// Binding is the binding identifier (32 hex digits).
	Binding string
	// VMUnixUID is the per-VM uid the files are made accessible to; never
	// zero.
	VMUnixUID uint32
	// Gen is the record's generation, at least 1; the store's record carries
	// the same number.
	Gen uint64
	// OpID is the operation that wrote this generation (32 hex digits).
	OpID string
	// CreateOp is the operation that created the binding (32 hex digits).
	CreateOp string
	// Clone is CloneReflink or CloneCopy.
	Clone string
	// Image is the image the root disk came from.
	Image Image
	// Files lists the files: the root disk, then the data disks by name, then
	// the seed. Encode accepts any order and writes this one.
	Files []File
}

type imageWire struct {
	Digest string `json:"digest"`
	Format string `json:"fmt"`
}

type fileWire struct {
	Name    string `json:"name"`
	Role    string `json:"role"`
	Ino     uint64 `json:"ino,string"`
	BtimeNS int64  `json:"btime_ns,string"`
	Stamp   string `json:"stamp"`
	SizeMin uint64 `json:"size_min,string,omitempty"`
	Size    uint64 `json:"size,string,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
}

type readyWire struct {
	V         int        `json:"v"`
	PoolUUID  string     `json:"pool_uuid"`
	VM        string     `json:"vm"`
	Binding   string     `json:"binding"`
	VMUnixUID uint32     `json:"vm_unix_uid,string"`
	Gen       uint64     `json:"gen,string"`
	OpID      string     `json:"op_id"`
	CreateOp  string     `json:"create_op"`
	Clone     string     `json:"clone"`
	Image     imageWire  `json:"image"`
	Files     []fileWire `json:"files"`
}

type sealedWire struct {
	readyWire
	CRC string `json:"crc"`
}

// fail reports whether a rule is broken and its guard is on.
func fail(g guard.Name, broken bool) bool { return broken && !guard.Off(g) }

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrReady, fmt.Sprintf(format, args...))
}

// dataFileName returns the file name of data disk name.
func dataFileName(name string) string { return dataPrefix + name + dataSuffix }

// dataDiskName returns the name inside "data-<name>.raw", or false.
func dataDiskName(file string) (string, bool) {
	if !strings.HasPrefix(file, dataPrefix) || !strings.HasSuffix(file, dataSuffix) {
		return "", false
	}
	n := strings.TrimSuffix(strings.TrimPrefix(file, dataPrefix), dataSuffix)
	return n, dataNameR.MatchString(n)
}

// validate applies the field rules of a record in canonical file order.
func (r *Ready) validate() error {
	switch {
	case !hex32RE.MatchString(r.PoolUUID):
		return refuse("pool_uuid")
	case !vmUIDRE.MatchString(r.VM):
		return refuse("vm")
	case !hex32RE.MatchString(r.Binding):
		return refuse("binding")
	case r.VMUnixUID == 0:
		return refuse("vm_unix_uid")
	case r.Gen == 0:
		return refuse("gen")
	case !hex32RE.MatchString(r.OpID):
		return refuse("op_id")
	case !hex32RE.MatchString(r.CreateOp):
		return refuse("create_op")
	case r.Clone != CloneReflink && r.Clone != CloneCopy:
		return refuse("clone")
	case !strings.HasPrefix(r.Image.Digest, digestScope) || !hex64RE.MatchString(strings.TrimPrefix(r.Image.Digest, digestScope)):
		return refuse("image digest")
	case r.Image.Format != FormatRaw && r.Image.Format != FormatQcow2:
		return refuse("image format")
	}
	return r.validateFiles()
}

func (r *Ready) validateFiles() error {
	var roots, seeds, data int
	prev, prevRank := "", 0
	for i := range r.Files {
		f := &r.Files[i]
		if rk := roleRank(f.Role); fail(guard.ReadyFileOrder, rk < prevRank) {
			return refuse("file %d out of order", i)
		} else if rk > prevRank {
			prevRank = rk
		}
		if f.Ino == 0 || f.BtimeNS <= 0 {
			return refuse("file %d identity", i)
		}
		cut := strings.LastIndexByte(f.Stamp, '/')
		if cut < 0 || !hex32RE.MatchString(f.Stamp[:cut]) || !hex32RE.MatchString(f.Stamp[cut+1:]) {
			return refuse("file %d stamp", i)
		}
		if fail(guard.ReadyStampBinding, f.Stamp[:cut] != r.Binding) {
			return refuse("file %d stamp names another binding", i)
		}
		switch f.Role {
		case RoleRoot:
			roots++
			if f.Name != RootName || f.SizeMin == 0 || f.Size != 0 || f.SHA256 != "" {
				return refuse("root disk")
			}
		case RoleData:
			data++
			if _, ok := dataDiskName(f.Name); !ok || f.SizeMin == 0 || f.Size != 0 || f.SHA256 != "" {
				return refuse("data disk %d", i)
			}
			if f.Name <= prev && prev != "" {
				return refuse("data disk order or duplicate")
			}
			prev = f.Name
		case RoleSeed:
			seeds++
			if f.Name != SeedName || f.Size == 0 || f.SizeMin != 0 || !hex64RE.MatchString(f.SHA256) {
				return refuse("seed")
			}
		default:
			return refuse("file %d role", i)
		}
	}
	if fail(guard.ReadyRoles, roots != 1 || seeds != 1) {
		return refuse("files need exactly one root disk and one seed")
	}
	if fail(guard.ReadyMaxData, data > MaxDataDisks) {
		return refuse("%d data disks", data)
	}
	return nil
}

// roleRank is the position of a role in the canonical file order.
func roleRank(role string) int {
	switch role {
	case RoleRoot:
		return 0
	case RoleData:
		return 1
	default:
		return 2
	}
}

// canonicalFiles returns a copy of files in canonical order: root, data disks
// by name, seed.
func canonicalFiles(files []File) []File {
	out := slices.Clone(files)
	slices.SortStableFunc(out, func(a, b File) int {
		if ra, rb := roleRank(a.Role), roleRank(b.Role); ra != rb {
			return ra - rb
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func (r *Ready) wire(version int) readyWire {
	w := readyWire{V: version, PoolUUID: r.PoolUUID, VM: r.VM, Binding: r.Binding, VMUnixUID: r.VMUnixUID,
		Gen: r.Gen, OpID: r.OpID, CreateOp: r.CreateOp, Clone: r.Clone,
		Image: imageWire{Digest: r.Image.Digest, Format: r.Image.Format}}
	for _, f := range r.Files {
		w.Files = append(w.Files, fileWire(f))
	}
	return w
}

func canonicalBody(w readyWire) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(w); err != nil {
		return nil, fmt.Errorf("encode ready record: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func crcOf(body []byte) string { return fmt.Sprintf("%0*x", crcLen, crc32.Checksum(body, crcTable)) }

// withCRC appends crc as the last member of the canonical body.
func withCRC(body []byte, crc string) []byte {
	out := make([]byte, 0, len(body)+len(crc)+10)
	out = append(out, body[:len(body)-1]...)
	out = append(out, `,"crc":"`...)
	out = append(out, crc...)
	return append(out, `"}`...)
}

// encode validates r and returns its sealed canonical encoding with version v
// (tests seal other versions to prove a decoder refuses them).
func encode(r *Ready, version int) ([]byte, error) {
	c := *r
	c.Files = canonicalFiles(r.Files)
	if err := c.validate(); err != nil {
		return nil, err
	}
	body, err := canonicalBody(c.wire(version))
	if err != nil {
		return nil, err
	}
	out := withCRC(body, crcOf(body))
	if len(out) > MaxSize {
		return nil, refuse("%d bytes", len(out))
	}
	return out, nil
}

// Encode returns the canonical, sealed encoding of r, or an error wrapping
// ErrReady when a field rule is broken. r.Files may be in any order.
func Encode(r *Ready) ([]byte, error) {
	if r == nil {
		return nil, refuse("nil record")
	}
	return encode(r, Version)
}

// Decode decodes and verifies a sealed record: the version, known members
// only, the CRC, the canonical form and the field rules. The error wraps
// ErrReady, and ErrVersion as well for a version this package does not read.
func Decode(b []byte) (*Ready, error) {
	if len(b) == 0 || len(b) > MaxSize {
		return nil, refuse("%d bytes", len(b))
	}
	var peek struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(b, &peek); err != nil {
		return nil, refuse("not a record")
	}
	if fail(guard.ReadyVersion, peek.V != Version) {
		return nil, fmt.Errorf("%w: %w: version %d", ErrReady, ErrVersion, peek.V)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var w sealedWire
	if err := dec.Decode(&w); err != nil {
		return nil, refuse("not a record")
	}
	if dec.More() || dec.InputOffset() != int64(len(b)) {
		return nil, refuse("trailing data")
	}
	body, err := canonicalBody(w.readyWire)
	if err != nil {
		return nil, err
	}
	if fail(guard.ReadyCRC, w.CRC != crcOf(body)) {
		return nil, refuse("seal")
	}
	if fail(guard.ReadyCanonical, !bytes.Equal(withCRC(body, w.CRC), b)) {
		return nil, refuse("not in canonical form")
	}
	r := &Ready{PoolUUID: w.PoolUUID, VM: w.VM, Binding: w.Binding, VMUnixUID: w.VMUnixUID, Gen: w.Gen, OpID: w.OpID,
		CreateOp: w.CreateOp, Clone: w.Clone, Image: Image{Digest: w.Image.Digest, Format: w.Image.Format}}
	for _, f := range w.Files {
		r.Files = append(r.Files, File(f))
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	return r, nil
}
