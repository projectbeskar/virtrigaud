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

package seed

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf16"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Names, labels and caps of the seed image.
const (
	// VolumeID is the volume label NoCloud looks for.
	VolumeID = "cidata"
	// UserDataName, MetaDataName and NetworkConfigName are the file names in
	// the image's root directory.
	UserDataName      = "user-data"
	MetaDataName      = "meta-data"
	NetworkConfigName = "network-config"
	// MaxUserData caps user-data.
	MaxUserData = 1 << 20
	// MaxMetaData caps meta-data.
	MaxMetaData = 64 << 10
	// MaxNetworkConfig caps network-config.
	MaxNetworkConfig = 256 << 10
	// MaxImageSize caps the whole image. The per-file caps keep every image
	// far below it.
	MaxImageSize = 16 << 20
	// SectorSize is the ISO 9660 logical block size.
	SectorSize = 2048

	// Sector numbers of the fixed part of the image.
	secPVD         = 16
	secSVD         = 17
	secTerminator  = 18
	secPathL       = 19
	secPathM       = 20
	secJolietPathL = 21
	secJolietPathM = 22
	secRoot        = 23
	secJolietRoot  = 24
	secData        = 25

	pathTableSize = 10
	volumeSpaceAt = 80
)

// FixedTime is the time stamp of every date in the image.
var FixedTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// ErrInput reports an input the writer refuses: too large.
var ErrInput = errors.New("seed: invalid input")

// Input is the content of a seed image. An empty NetworkConfig leaves the
// file out. UserData and MetaData are always written, empty or not; whether
// cloud-init accepts them is the caller's policy (meta-data needs an
// instance-id).
type Input struct {
	// UserData is the content of user-data.
	UserData []byte
	// MetaData is the content of meta-data.
	MetaData []byte
	// NetworkConfig is the content of network-config; empty means no file.
	NetworkConfig []byte
}

type entry struct {
	name string // Rock Ridge and Joliet name
	iso  string // ISO 9660 level 1 identifier with version
	data []byte
	lba  uint32
	secs uint32
}

func (in Input) validate() error {
	if len(in.UserData) > MaxUserData && !guard.Off(guard.SeedCapUserData) {
		return fmt.Errorf("%w: %s is %d bytes, the limit is %d", ErrInput, UserDataName, len(in.UserData), MaxUserData)
	}
	if len(in.MetaData) > MaxMetaData && !guard.Off(guard.SeedCapMetaData) {
		return fmt.Errorf("%w: %s is %d bytes, the limit is %d", ErrInput, MetaDataName, len(in.MetaData), MaxMetaData)
	}
	if len(in.NetworkConfig) > MaxNetworkConfig && !guard.Off(guard.SeedCapNetworkConfig) {
		return fmt.Errorf("%w: %s is %d bytes, the limit is %d", ErrInput, NetworkConfigName, len(in.NetworkConfig), MaxNetworkConfig)
	}
	return nil
}

// plan assigns the extents. Entries are in identifier order, as ISO 9660
// requires of a directory.
func plan(in Input) ([]entry, uint32, error) {
	if err := in.validate(); err != nil {
		return nil, 0, err
	}
	es := []entry{{name: MetaDataName, iso: "META_DAT.;1", data: in.MetaData}}
	if len(in.NetworkConfig) > 0 {
		es = append(es, entry{name: NetworkConfigName, iso: "NETWORK_.;1", data: in.NetworkConfig})
	}
	es = append(es, entry{name: UserDataName, iso: "USER_DAT.;1", data: in.UserData})
	lba := uint32(secData)
	for i := range es {
		es[i].lba = lba
		es[i].secs = max(1, uint32((len(es[i].data)+SectorSize-1)/SectorSize))
		lba += es[i].secs
	}
	return es, lba, nil
}

// Size returns the size of the image Write would write for in.
func Size(in Input) (int64, error) {
	_, total, err := plan(in)
	if err != nil {
		return 0, err
	}
	return int64(total) * SectorSize, nil
}

// Bytes returns the image in memory.
func Bytes(in Input) ([]byte, error) {
	size, err := Size(in)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, size)
	w := appendWriter{&buf}
	if _, err := Write(w, in); err != nil {
		return nil, err
	}
	return buf, nil
}

type appendWriter struct{ b *[]byte }

func (a appendWriter) Write(p []byte) (int, error) { *a.b = append(*a.b, p...); return len(p), nil }

// Write writes the image for in to w and returns the number of bytes
// written. It writes the fixed part first and then each file followed by the
// zero padding to its sector boundary, in a few large writes, never seeking.
// The error wraps ErrInput for a refused input, otherwise the writer's.
func Write(w io.Writer, in Input) (int64, error) {
	es, total, err := plan(in)
	if err != nil {
		return 0, err
	}
	hdr := header(es, total)
	n, err := w.Write(hdr)
	written := int64(n)
	if err != nil {
		return written, fmt.Errorf("write seed image header: %w", err)
	}
	var pad [SectorSize]byte
	for _, e := range es {
		n, err = w.Write(e.data)
		written += int64(n)
		if err != nil {
			return written, fmt.Errorf("write seed image %s: %w", e.name, err)
		}
		n, err = w.Write(pad[:int(e.secs)*SectorSize-len(e.data)])
		written += int64(n)
		if err != nil {
			return written, fmt.Errorf("write seed image %s padding: %w", e.name, err)
		}
	}
	return written, nil
}

// header builds the sectors before the file data.
func header(es []entry, total uint32) []byte {
	img := make([]byte, secData*SectorSize)
	sector := func(n int) []byte { return img[n*SectorSize : (n+1)*SectorSize] }

	primaryRoot := dirRecord([]byte{0}, secRoot, SectorSize, flagDir, nil)
	jolietRoot := dirRecord([]byte{0}, secJolietRoot, SectorSize, flagDir, nil)
	copy(sector(secPVD), volumeDescriptor(1, total, false, primaryRoot))
	copy(sector(secSVD), volumeDescriptor(2, total, true, jolietRoot))
	copy(sector(secTerminator), []byte{255, 'C', 'D', '0', '0', '1', 1})

	copy(sector(secPathL), pathTable(secRoot, binary.LittleEndian))
	copy(sector(secPathM), pathTable(secRoot, binary.BigEndian))
	copy(sector(secJolietPathL), pathTable(secJolietRoot, binary.LittleEndian))
	copy(sector(secJolietPathM), pathTable(secJolietRoot, binary.BigEndian))

	// Primary root: "." carries SP, then RR, PX, TF; ".." and files carry RR,
	// PX, TF (and NM for files).
	var dir, jdir []byte
	dir = append(dir, dirRecord([]byte{0}, secRoot, SectorSize, flagDir, append(spEntry(), rrDir()...))...)
	dir = append(dir, dirRecord([]byte{1}, secRoot, SectorSize, flagDir, rrDir())...)
	jdir = append(jdir, dirRecord([]byte{0}, secJolietRoot, SectorSize, flagDir, nil)...)
	jdir = append(jdir, dirRecord([]byte{1}, secJolietRoot, SectorSize, flagDir, nil)...)
	for _, e := range es {
		size := uint32(len(e.data))
		dir = append(dir, dirRecord([]byte(e.iso), e.lba, size, 0, rrFile(e.name))...)
		jdir = append(jdir, dirRecord(ucs2(e.name), e.lba, size, 0, nil)...)
	}
	copy(sector(secRoot), dir)
	copy(sector(secJolietRoot), jdir)
	return img
}

const flagDir = 2

func put16both(b []byte, v uint16) {
	binary.LittleEndian.PutUint16(b, v)
	binary.BigEndian.PutUint16(b[2:], v)
}

func put32both(b []byte, v uint32) {
	binary.LittleEndian.PutUint32(b, v)
	binary.BigEndian.PutUint32(b[4:], v)
}

// recordDate is the 7-byte date of a directory record.
func recordDate() []byte {
	t := FixedTime.UTC()
	return []byte{byte(t.Year() - 1900), byte(t.Month()), byte(t.Day()), byte(t.Hour()), byte(t.Minute()), byte(t.Second()), 0}
}

// volumeDate is the 17-byte date of a volume descriptor.
func volumeDate() []byte {
	t := FixedTime.UTC()
	return append([]byte(t.Format("20060102150405")+"00"), 0)
}

// dirRecord builds one directory record. su is the system use area (Rock
// Ridge); a zero byte is appended when its length is odd.
func dirRecord(id []byte, lba, size uint32, flags byte, su []byte) []byte {
	n := 33 + len(id)
	if len(id)%2 == 0 {
		n++ // padding byte so that the system use area starts on an even offset
	}
	if len(su)%2 == 1 {
		su = append(append([]byte(nil), su...), 0) // keep the record length even
	}
	n += len(su)
	r := make([]byte, n)
	r[0] = byte(n)
	put32both(r[2:], lba)
	put32both(r[10:], size)
	copy(r[18:], recordDate())
	r[25] = flags
	put16both(r[28:], 1)
	r[32] = byte(len(id))
	copy(r[33:], id)
	copy(r[n-len(su):], su)
	return r
}

// pathTable is the path table of a tree with only the root directory.
func pathTable(rootLBA uint32, bo binary.ByteOrder) []byte {
	t := make([]byte, pathTableSize)
	t[0] = 1
	bo.PutUint32(t[2:], rootLBA)
	bo.PutUint16(t[6:], 1)
	return t
}

// ucs2 encodes s as UCS-2 big-endian (names here are ASCII).
func ucs2(s string) []byte {
	units := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(units))
	for i, u := range units {
		binary.BigEndian.PutUint16(b[2*i:], u)
	}
	return b
}

// volumeDescriptor builds the primary (type 1) or Joliet (type 2) descriptor.
func volumeDescriptor(typ byte, total uint32, joliet bool, root []byte) []byte {
	d := make([]byte, SectorSize)
	d[0] = typ
	copy(d[1:], "CD001")
	d[6] = 1
	text := func(off, n int, s string) {
		if joliet {
			for i := 0; i < n/2; i++ {
				binary.BigEndian.PutUint16(d[off+2*i:], ' ')
			}
			copy(d[off:], ucs2(s))
			return
		}
		for i := 0; i < n; i++ {
			d[off+i] = ' '
		}
		copy(d[off:], s)
	}
	text(8, 32, "")
	text(40, 32, VolumeID)
	put32both(d[volumeSpaceAt:], total)
	if joliet {
		copy(d[88:], "%/E")
	}
	put16both(d[120:], 1)
	put16both(d[124:], 1)
	put16both(d[128:], SectorSize)
	put32both(d[132:], pathTableSize)
	lroot, mroot, jl, jm := uint32(secPathL), uint32(secPathM), uint32(secJolietPathL), uint32(secJolietPathM)
	if joliet {
		lroot, mroot = jl, jm
	}
	binary.LittleEndian.PutUint32(d[140:], lroot)
	binary.BigEndian.PutUint32(d[148:], mroot)
	copy(d[156:], root)
	text(190, 128, "")
	text(318, 128, "")
	text(446, 128, "")
	text(574, 128, "")
	for _, off := range []int{702, 739, 776} {
		if joliet {
			text(off, 36, "")
			continue
		}
		text(off, 37, "")
	}
	copy(d[813:], volumeDate())
	copy(d[830:], volumeDate())
	copy(d[847:], []byte("0000000000000000\x00"))
	copy(d[864:], []byte("0000000000000000\x00"))
	d[881] = 1
	return d
}

// Rock Ridge system use entries.

func spEntry() []byte { return []byte{'S', 'P', 7, 1, 0xBE, 0xEF, 0} }

func rrHeader(flags byte) []byte { return []byte{'R', 'R', 5, 1, flags} }

func pxEntry(mode, nlink uint32) []byte {
	e := []byte{'P', 'X', 36, 1}
	e = append(e, make([]byte, 32)...)
	put32both(e[4:], mode)
	put32both(e[12:], nlink)
	put32both(e[20:], 0)
	put32both(e[28:], 0)
	return e
}

func tfEntry() []byte {
	e := []byte{'T', 'F', 26, 1, 0x0E}
	for i := 0; i < 3; i++ {
		e = append(e, recordDate()...)
	}
	return e
}

const (
	rrPX = 1
	rrNM = 8
	rrTF = 128

	modeDir  = 0o040555
	modeFile = 0o100444
)

func rrDir() []byte {
	return concat(rrHeader(rrPX|rrTF), pxEntry(modeDir, 2), tfEntry())
}

func rrFile(name string) []byte {
	nm := append([]byte{'N', 'M', byte(5 + len(name)), 1, 0}, name...)
	return concat(rrHeader(rrPX|rrTF|rrNM), pxEntry(modeFile, 1), tfEntry(), nm)
}

func concat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
