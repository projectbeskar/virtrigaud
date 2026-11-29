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
	"sort"
	"strings"
)

// A minimal, strict ISO 9660 reader for the tests: it reads the primary tree
// (with Rock Ridge names) and the Joliet tree independently and returns each
// tree's files.

type isoImage struct {
	volumeID      string
	jolietVolume  string
	sectors       int
	primary       map[string][]byte // Rock Ridge names
	primaryPlain  map[string][]byte // ISO identifiers without ";1"
	joliet        map[string][]byte
	hasRockRidge  bool
	pathTableRoot [2][2]uint32 // [descriptor][little, big]
}

var errISO = errors.New("iso: malformed image")

func isoErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errISO, fmt.Sprintf(format, args...))
}

func both32(b []byte) (uint32, error) {
	l, m := binary.LittleEndian.Uint32(b), binary.BigEndian.Uint32(b[4:])
	if l != m {
		return 0, isoErr("both-endian 32 differs")
	}
	return l, nil
}

func both16(b []byte) (uint16, error) {
	l, m := binary.LittleEndian.Uint16(b), binary.BigEndian.Uint16(b[2:])
	if l != m {
		return 0, isoErr("both-endian 16 differs")
	}
	return l, nil
}

func sector(img []byte, n int) ([]byte, error) {
	if n < 0 || (n+1)*SectorSize > len(img) {
		return nil, isoErr("sector %d beyond the image", n)
	}
	return img[n*SectorSize : (n+1)*SectorSize], nil
}

func trimText(b []byte, joliet bool) string {
	if joliet {
		u := make([]rune, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			u = append(u, rune(binary.BigEndian.Uint16(b[i:])))
		}
		return strings.TrimRight(string(u), " ")
	}
	return strings.TrimRight(string(b), " ")
}

// readISO parses img and checks the structure it relies on.
func readISO(img []byte) (*isoImage, error) {
	if len(img)%SectorSize != 0 || len(img) < 19*SectorSize {
		return nil, isoErr("size %d", len(img))
	}
	out := &isoImage{sectors: len(img) / SectorSize}
	for i := 0; i < secPVD; i++ {
		s, _ := sector(img, i)
		for _, c := range s {
			if c != 0 {
				return nil, isoErr("system area not zero")
			}
		}
	}
	pvd, _ := sector(img, secPVD)
	svd, _ := sector(img, secSVD)
	term, err := sector(img, secTerminator)
	if err != nil {
		return nil, err
	}
	for name, d := range map[string][]byte{"pvd": pvd, "svd": svd, "term": term} {
		if string(d[1:6]) != "CD001" || d[6] != 1 {
			return nil, isoErr("%s identifier", name)
		}
	}
	if pvd[0] != 1 || svd[0] != 2 || term[0] != 255 {
		return nil, isoErr("descriptor types")
	}
	if string(svd[88:91]) != "%/E" {
		return nil, isoErr("joliet escape sequence")
	}
	out.volumeID = trimText(pvd[40:72], false)
	out.jolietVolume = trimText(svd[40:72], true)
	for di, d := range [][]byte{pvd, svd} {
		total, err := both32(d[80:])
		if err != nil || int(total) != out.sectors {
			return nil, isoErr("volume space size")
		}
		if v, err := both16(d[120:]); err != nil || v != 1 {
			return nil, isoErr("volume set size")
		}
		if v, err := both16(d[124:]); err != nil || v != 1 {
			return nil, isoErr("volume sequence number")
		}
		if v, err := both16(d[128:]); err != nil || v != SectorSize {
			return nil, isoErr("logical block size")
		}
		if v, err := both32(d[132:]); err != nil || v != pathTableSize {
			return nil, isoErr("path table size")
		}
		// Path tables: one root entry each.
		l, m := binary.LittleEndian.Uint32(d[140:]), binary.BigEndian.Uint32(d[148:])
		for i, loc := range []uint32{l, m} {
			pt, err := sector(img, int(loc))
			if err != nil {
				return nil, err
			}
			bo := binary.ByteOrder(binary.LittleEndian)
			if i == 1 {
				bo = binary.BigEndian
			}
			if pt[0] != 1 || pt[1] != 0 || bo.Uint16(pt[6:]) != 1 || pt[8] != 0 {
				return nil, isoErr("path table entry")
			}
			out.pathTableRoot[di][i] = bo.Uint32(pt[2:])
		}
	}
	var err1 error
	out.primary, out.primaryPlain, out.hasRockRidge, err1 = readTree(img, pvd[156:190], false)
	if err1 != nil {
		return nil, err1
	}
	out.joliet, _, _, err1 = readTree(img, svd[156:190], true)
	if err1 != nil {
		return nil, err1
	}
	return out, nil
}

// readTree reads the root directory named by the 34-byte root record.
func readTree(img []byte, rootRec []byte, joliet bool) (rr, plain map[string][]byte, hasRR bool, err error) {
	if rootRec[0] != 34 || rootRec[25]&flagDir == 0 || rootRec[32] != 1 || rootRec[33] != 0 {
		return nil, nil, false, isoErr("root record")
	}
	lba, err := both32(rootRec[2:])
	if err != nil {
		return nil, nil, false, err
	}
	size, err := both32(rootRec[10:])
	if err != nil || size%SectorSize != 0 || size == 0 {
		return nil, nil, false, isoErr("root size")
	}
	if int(lba)*SectorSize+int(size) > len(img) {
		return nil, nil, false, isoErr("root extent")
	}
	dir := img[int(lba)*SectorSize : int(lba)*SectorSize+int(size)]
	rr, plain = map[string][]byte{}, map[string][]byte{}
	prevID := ""
	for off, idx := 0, 0; off < len(dir) && dir[off] != 0; idx++ {
		n := int(dir[off])
		if n < 34 || off+n > len(dir) || n%2 != 0 {
			return nil, nil, false, isoErr("record length %d at %d", n, off)
		}
		rec := dir[off : off+n]
		off += n
		if rec[1] != 0 {
			return nil, nil, false, isoErr("extended attribute length")
		}
		idLen := int(rec[32])
		if 33+idLen > n {
			return nil, nil, false, isoErr("identifier length")
		}
		id := rec[33 : 33+idLen]
		su := rec[33+idLen:]
		if idLen%2 == 0 {
			if len(su) == 0 || su[0] != 0 {
				return nil, nil, false, isoErr("padding byte")
			}
			su = su[1:]
		}
		extent, err := both32(rec[2:])
		if err != nil {
			return nil, nil, false, err
		}
		length, err := both32(rec[10:])
		if err != nil {
			return nil, nil, false, err
		}
		if v, err := both16(rec[28:]); err != nil || v != 1 {
			return nil, nil, false, isoErr("record volume sequence number")
		}
		if idx == 0 || idx == 1 {
			if idLen != 1 || id[0] != byte(idx) || rec[25] != flagDir || extent != lba {
				return nil, nil, false, isoErr("dot entries")
			}
			if idx == 0 && !joliet {
				if len(su) < 7 || su[0] != 'S' || su[1] != 'P' || su[4] != 0xBE || su[5] != 0xEF {
					return nil, nil, false, isoErr("no SP entry in the root")
				}
				hasRR = true
			}
			continue
		}
		if rec[25] != 0 {
			return nil, nil, false, isoErr("a subdirectory")
		}
		if int(extent)*SectorSize+int(length) > len(img) {
			return nil, nil, false, isoErr("file extent")
		}
		data := img[int(extent)*SectorSize : int(extent)*SectorSize+int(length)]
		name := ""
		if joliet {
			if idLen%2 != 0 {
				return nil, nil, false, isoErr("joliet identifier length")
			}
			name = trimText(id, true)
			if prev := prevID; prev != "" && !(prev < name) {
				return nil, nil, false, isoErr("joliet order")
			}
			prevID = name
			rr[name] = data
			continue
		}
		pid := string(id)
		if prevID != "" && !(prevID < pid) {
			return nil, nil, false, isoErr("primary order")
		}
		prevID = pid
		plain[strings.TrimSuffix(pid, ";1")] = data
		nm, err := rockRidgeName(su)
		if err != nil {
			return nil, nil, false, err
		}
		rr[nm] = data
	}
	return rr, plain, hasRR, nil
}

// rockRidgeName walks a system use area and returns its NM name.
func rockRidgeName(su []byte) (string, error) {
	name, seen := "", map[string]bool{}
	for len(su) >= 4 {
		n := int(su[2])
		if n < 4 || n > len(su) {
			return "", isoErr("system use entry length")
		}
		sig := string(su[:2])
		switch sig {
		case "NM":
			if su[3] != 1 || su[4] != 0 {
				return "", isoErr("NM version or flags")
			}
			name += string(su[5:n])
		case "RR", "PX", "TF":
		default:
			if sig == "\x00\x00" {
				return name, nil
			}
			return "", isoErr("unknown system use entry %q", sig)
		}
		if sig == "PX" && (n != 36 || binary.LittleEndian.Uint32(su[4:]) != modeFile) {
			return "", isoErr("PX entry")
		}
		seen[sig] = true
		su = su[n:]
	}
	if name == "" || !seen["RR"] || !seen["PX"] || !seen["TF"] {
		return "", isoErr("incomplete Rock Ridge entries")
	}
	return name, nil
}

// names returns the sorted keys of a file map.
func names(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
