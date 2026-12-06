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

// Package jcorrupt damages a copy of the agent's journal store (its bbolt
// file) in the shapes a failing disk produces, so that a power-loss replay
// can check that the agent quarantines a corrupted journal instead of
// accepting it. It only ever damages pages the store has in use under its
// newest meta page (leaf pages that hold records), never free space:
// damage there would be legitimately invisible.
//
// Shapes:
//
//   - zero-suffix: the last 512-byte sector of a leaf page's used bytes, and
//     everything after it in the page, are zeroed (a torn page write);
//   - bit-flip: one bit in the middle of a record's value is flipped, the
//     record being followed by another valid record in the same page;
//   - stale-page: a leaf page is replaced by the same page of an older copy
//     of the store (a lost write that leaves the previous contents).
//
// It must only ever be pointed at a throw-away copy of a store.
package jcorrupt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Shape is a corruption shape.
type Shape string

// Corruption shapes.
const (
	// ZeroSuffix zeroes the tail of a leaf page's used bytes.
	ZeroSuffix Shape = "zero-suffix"
	// BitFlip flips one bit inside a record that has a valid successor.
	BitFlip Shape = "bit-flip"
	// StalePage puts back an older copy of a leaf page.
	StalePage Shape = "stale-page"
)

// Shapes are every shape, in a stable order.
var Shapes = []Shape{ZeroSuffix, BitFlip, StalePage}

// ErrNotApplicable reports a store with no page the shape can damage (for
// example no page that differs from the older copy).
var ErrNotApplicable = errors.New("jcorrupt: the shape does not apply to this store")

// bbolt page layout (go.etcd.io/bbolt/internal/common).
const (
	pageHeaderSize  = 16
	leafElementSize = 16
	bucketLeafFlag  = 0x01
	sectorSize      = 512
	pageTypeLeaf    = "leaf"
)

// Result says what was damaged.
type Result struct {
	// Shape is the shape applied.
	Shape Shape `json:"shape"`
	// Page is the damaged page.
	Page int `json:"page"`
	// Offset is the file offset of the first damaged byte.
	Offset int64 `json:"offset"`
	// Length is the number of bytes changed or overwritten.
	Length int `json:"length"`
}

// leafPages returns the page size and the leaf pages in use in the store at
// path, read through bbolt in read-only mode.
func leafPages(path string) (int, []int, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true, PreLoadFreelist: true, Timeout: time.Second})
	if err != nil {
		return 0, nil, fmt.Errorf("jcorrupt: open %s: %w", path, err)
	}
	defer func() { _ = db.Close() }()
	var leaves []int
	err = db.View(func(tx *bolt.Tx) error {
		for id := 2; ; id++ {
			pi, err := tx.Page(id)
			if err != nil {
				return err
			}
			if pi == nil {
				return nil
			}
			if pi.Type == pageTypeLeaf && pi.Count > 0 {
				leaves = append(leaves, id)
			}
			id += pi.OverflowCount
		}
	})
	if err != nil {
		return 0, nil, fmt.Errorf("jcorrupt: read the pages of %s: %w", path, err)
	}
	return db.Info().PageSize, leaves, nil
}

// element is a leaf element's position in its page.
type element struct {
	flags              uint32
	valueOff, valueLen int
}

// elements decodes the elements of a leaf page.
func elements(page []byte) ([]element, int, error) {
	if len(page) < pageHeaderSize {
		return nil, 0, errors.New("jcorrupt: short page")
	}
	count := int(binary.LittleEndian.Uint16(page[10:]))
	out := make([]element, 0, count)
	usedEnd := pageHeaderSize + count*leafElementSize
	for i := 0; i < count; i++ {
		at := pageHeaderSize + i*leafElementSize
		if at+leafElementSize > len(page) {
			return nil, 0, errors.New("jcorrupt: element past the page")
		}
		flags := binary.LittleEndian.Uint32(page[at:])
		pos, ks, vs := int(binary.LittleEndian.Uint32(page[at+4:])), int(binary.LittleEndian.Uint32(page[at+8:])), int(binary.LittleEndian.Uint32(page[at+12:]))
		e := element{flags: flags, valueOff: at + pos + ks, valueLen: vs}
		if e.valueOff+vs > len(page) || e.valueOff < at {
			return nil, 0, errors.New("jcorrupt: record past the page")
		}
		usedEnd = max(usedEnd, e.valueOff+vs)
		out = append(out, e)
	}
	return out, usedEnd, nil
}

// bucketHeaderSize is the size of a bucket value's header (root page,
// sequence); an inline bucket (root 0) has its page right after it.
const bucketHeaderSize = 16

// record is a record value's position in a page, and whether another
// record follows it in the same (possibly inline) page.
type record struct {
	off, n    int
	successor bool
}

// records returns the records of a leaf page, descending into inline
// buckets, whose records sit inside their bucket element's value: a small
// store keeps most of its records there.
func records(page []byte, depth int) []record {
	els, _, err := elements(page)
	if err != nil || depth > 8 {
		return nil
	}
	var out []record
	for i, e := range els {
		v := page[e.valueOff : e.valueOff+e.valueLen]
		if e.flags&bucketLeafFlag != 0 {
			if len(v) > bucketHeaderSize+pageHeaderSize && binary.LittleEndian.Uint64(v) == 0 {
				for _, r := range records(v[bucketHeaderSize:], depth+1) {
					r.off += e.valueOff + bucketHeaderSize
					out = append(out, r)
				}
			}
			continue
		}
		if e.valueLen > 0 {
			out = append(out, record{off: e.valueOff, n: e.valueLen, successor: i+1 < len(els)})
		}
	}
	return out
}

// readPage reads page id (with its overflow) of f.
func readPage(f *os.File, id, pageSize int) ([]byte, error) {
	hdr := make([]byte, pageHeaderSize)
	if _, err := f.ReadAt(hdr, int64(id)*int64(pageSize)); err != nil {
		return nil, fmt.Errorf("jcorrupt: read page %d: %w", id, err)
	}
	n := (1 + int(binary.LittleEndian.Uint32(hdr[12:]))) * pageSize
	b := make([]byte, n)
	if _, err := f.ReadAt(b, int64(id)*int64(pageSize)); err != nil {
		return nil, fmt.Errorf("jcorrupt: read page %d: %w", id, err)
	}
	return b, nil
}

// Apply damages the store file at path in shape, choosing the page with
// seed. older is an older copy of the same store (StalePage only). The file
// is synced before Apply returns.
func Apply(path string, shape Shape, older string, seed uint64) (Result, error) {
	pageSize, leaves, err := leafPages(path)
	if err != nil {
		return Result{}, err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- a throw-away copy named by the replay
	if err != nil {
		return Result{}, fmt.Errorf("jcorrupt: %w", err)
	}
	defer func() { _ = f.Close() }()
	rng := rand.New(rand.NewPCG(seed, seed^0x6a09e667f3bcc908)) // #nosec G404 -- seeded on purpose: a seed must replay the same corruption
	rng.Shuffle(len(leaves), func(i, j int) { leaves[i], leaves[j] = leaves[j], leaves[i] })

	var old *os.File
	if shape == StalePage {
		if old, err = os.Open(older); err != nil { // #nosec G304 -- the replay's pristine copy
			return Result{}, fmt.Errorf("jcorrupt: open the older copy: %w", err)
		}
		defer func() { _ = old.Close() }()
	}
	for _, id := range leaves {
		page, err := readPage(f, id, pageSize)
		if err != nil {
			return Result{}, err
		}
		_, usedEnd, err := elements(page)
		if err != nil {
			continue
		}
		base := int64(id) * int64(pageSize)
		var res Result
		var patch []byte
		switch shape {
		case ZeroSuffix:
			from := (usedEnd - 1) / sectorSize * sectorSize
			if from < pageHeaderSize {
				continue
			}
			patch, res = make([]byte, len(page)-from), Result{Offset: base + int64(from)}
		case BitFlip:
			var cands []record
			for _, r := range records(page, 0) {
				if r.successor {
					cands = append(cands, r)
				}
			}
			if len(cands) == 0 {
				continue
			}
			r := cands[rng.IntN(len(cands))]
			at := r.off + r.n/2
			patch, res = []byte{page[at] ^ byte(1<<rng.IntN(8))}, Result{Offset: base + int64(at)}
		case StalePage:
			prev := make([]byte, len(page))
			if n, err := old.ReadAt(prev, base); n != len(prev) || err != nil || bytes.Equal(prev, page) {
				continue
			}
			patch, res = prev, Result{Offset: base}
		default:
			return Result{}, fmt.Errorf("jcorrupt: unknown shape %q", shape)
		}
		if _, err := f.WriteAt(patch, res.Offset); err != nil {
			return Result{}, fmt.Errorf("jcorrupt: write page %d: %w", id, err)
		}
		if err := f.Sync(); err != nil {
			return Result{}, fmt.Errorf("jcorrupt: sync: %w", err)
		}
		res.Shape, res.Page, res.Length = shape, id, len(patch)
		return res, nil
	}
	return Result{}, fmt.Errorf("%w: %s", ErrNotApplicable, shape)
}
