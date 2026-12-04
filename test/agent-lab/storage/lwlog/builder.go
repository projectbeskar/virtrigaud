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

package lwlog

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// Builder writes a dm-log-writes log in memory, in the kernel's layout. Tests
// use it to build synthetic logs; nothing here touches a device.
type Builder struct {
	ss      int64
	body    bytes.Buffer
	entries uint64
	err     error
}

// NewBuilder returns a Builder of a log with the given sector size.
func NewBuilder(sectorSize int64) *Builder {
	return &Builder{ss: sectorSize}
}

// entry appends one entry: its header block (with text for a mark) and data.
func (b *Builder) entry(sector, sectors, flags uint64, text string, data []byte) *Builder {
	if b.err != nil {
		return b
	}
	if int64(len(text)) > b.ss-headerSize {
		b.err = fmt.Errorf("lwlog: mark of %d bytes", len(text))
		return b
	}
	hdr := make([]byte, b.ss)
	binary.LittleEndian.PutUint64(hdr[0:], sector)
	binary.LittleEndian.PutUint64(hdr[8:], sectors)
	binary.LittleEndian.PutUint64(hdr[16:], flags)
	binary.LittleEndian.PutUint64(hdr[24:], uint64(len(text)))
	copy(hdr[headerSize:], text)
	b.body.Write(hdr)
	b.body.Write(data)
	b.entries++
	return b
}

// Write logs a write of data (a whole number of sectors) at sector, with
// extra flags (FlagFUA, FlagFlush, FlagMetadata).
func (b *Builder) Write(sector uint64, data []byte, flags uint64) *Builder {
	if int64(len(data))%b.ss != 0 || len(data) == 0 {
		if b.err == nil {
			b.err = fmt.Errorf("lwlog: write of %d bytes with sector size %d", len(data), b.ss)
		}
		return b
	}
	return b.entry(sector, uint64(int64(len(data))/b.ss), flags&^(FlagMark|FlagDiscard), "", data) // #nosec G115 -- a test length
}

// Discard logs a discard of sectors sectors at sector.
func (b *Builder) Discard(sector, sectors uint64) *Builder {
	return b.entry(sector, sectors, FlagDiscard, "", nil)
}

// Flush logs an empty FLUSH.
func (b *Builder) Flush() *Builder { return b.entry(0, 0, FlagFlush, "", nil) }

// Mark logs a mark with text.
func (b *Builder) Mark(text string) *Builder { return b.entry(0, 0, FlagMark, text, nil) }

// Bytes returns the log: the super block, padded to a sector, then the
// entries.
func (b *Builder) Bytes() ([]byte, error) {
	if b.err != nil {
		return nil, b.err
	}
	sb := make([]byte, b.ss)
	binary.LittleEndian.PutUint64(sb[0:], Magic)
	binary.LittleEndian.PutUint64(sb[8:], Version)
	binary.LittleEndian.PutUint64(sb[16:], b.entries)
	binary.LittleEndian.PutUint32(sb[24:], uint32(b.ss)) // #nosec G115 -- a sector size
	return append(sb, b.body.Bytes()...), nil
}
