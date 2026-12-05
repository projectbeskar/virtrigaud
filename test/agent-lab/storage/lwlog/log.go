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

// Package lwlog reads the logs of the Linux dm-log-writes target, enumerates
// the crash states a log allows, builds the image of a crash state, and pairs
// the crash states of two logs (a state directory device and a storage pool
// device) under the ordering their shared marks prove.
//
// # Log format
//
// A dm-log-writes log starts with a super block at offset 0 (magic, version,
// number of entries, sector size; little-endian). Each entry follows at the
// next sector-size boundary: a 32-byte header (sector, number of sectors,
// flags, data length) in its own block, then, for a write that is not a
// discard, its data in the next number-of-sectors blocks. Sectors and
// lengths count blocks of the log's sector size. A mark carries its text in
// the header block, after the 32 bytes. Entries are logged in completion
// order.
//
// # Durability model
//
// A FLUSH makes every entry logged before it durable. A FUA write is durable
// once it completed. Every other completed write is volatile until the next
// FLUSH: any subset of the volatile writes may survive a power loss, and a
// multi-block write may survive in part (torn). Everything before the start
// mark is the base: the guest syncs before it writes that mark, so the base
// is durable in every state.
//
// # Log position and time
//
// The kernel (drivers/md/dm-log-writes.c) logs marks and FUA writes when
// they are issued or complete, but keeps every other completed write on a
// list of unflushed blocks and logs that list, in one batch, just before the
// next FLUSH entry. A volatile write logged after a mark may therefore have
// completed before that mark. The package never takes log position as time
// for such a write.
//
// Its one timing heuristic is the in-flight allowance
// (DeviceOptions.InFlightMarks, default 1): how many marks may be logged
// while one I/O is in flight. A volatile write counts as surely following
// only the marks logged that many marks before the previous FLUSH entry (the
// FLUSH it followed may itself have been in flight); a FUA write, the marks
// logged that many marks before it; and a crash before a FLUSH completed may
// also keep the writes of the next batch. A crash state is taken to follow
// only the marks logged before the last entry it holds that is logged on
// completion (a FLUSH or a FUA write).
//
// The package is pure Go and needs no privilege: the guest scripts do the
// device work.
package lwlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
)

// Log format constants of dm-log-writes (drivers/md/dm-log-writes.c).
const (
	// Magic is the super block's magic number.
	Magic uint64 = 0x6a736677736872
	// Version is the only log version this package reads.
	Version uint64 = 1
	// FlagFlush marks a FLUSH (a request with REQ_PREFLUSH).
	FlagFlush uint64 = 1 << 0
	// FlagFUA marks a FUA write.
	FlagFUA uint64 = 1 << 1
	// FlagDiscard marks a discard: no data follows.
	FlagDiscard uint64 = 1 << 2
	// FlagMark marks a mark: its text follows the header.
	FlagMark uint64 = 1 << 3
	// FlagMetadata marks a metadata write.
	FlagMetadata uint64 = 1 << 4

	superSize  = 28
	headerSize = 32
	// minSectorSize and maxSectorSize bound the sector size a log may name.
	minSectorSize = 512
	maxSectorSize = 64 << 10
)

// ErrFormat reports a log this package cannot read.
var ErrFormat = errors.New("lwlog: not a dm-log-writes log")

// Entry is one log entry.
type Entry struct {
	// Index is the entry's position in the log, from 0.
	Index int
	// Sector is the first sector written, in units of the log's sector
	// size.
	Sector uint64
	// Sectors is the number of sectors written (0 for a FLUSH or a mark).
	Sectors uint64
	// Flags are the Flag* bits.
	Flags uint64
	// Mark is a mark's text.
	Mark string
	// dataOff is the log offset of the entry's data.
	dataOff int64
}

// IsWrite reports whether e changes the device: a write or a discard.
func (e Entry) IsWrite() bool { return e.Sectors > 0 && e.Flags&FlagMark == 0 }

// IsFlush reports whether e is a FLUSH.
func (e Entry) IsFlush() bool { return e.Flags&FlagFlush != 0 }

// IsFUA reports whether e is a FUA write.
func (e Entry) IsFUA() bool { return e.Flags&FlagFUA != 0 && e.IsWrite() }

// IsMark reports whether e is a mark.
func (e Entry) IsMark() bool { return e.Flags&FlagMark != 0 }

// IsDiscard reports whether e is a discard.
func (e Entry) IsDiscard() bool { return e.Flags&FlagDiscard != 0 }

// Mark is a mark of a log.
type Mark struct {
	// Index is the mark entry's index.
	Index int
	// Text is the mark's text.
	Text string
}

// Log is a parsed log. Entry data is read on demand from the reader it was
// parsed from.
type Log struct {
	r io.ReaderAt
	// SectorSize is the log's sector size in bytes.
	SectorSize int64
	// Entries are the log's entries, in log order.
	Entries []Entry
}

// Parse reads the super block and every entry header of the log behind r,
// which must stay readable while the Log is used. size is the log's size in
// bytes, a bound on what the super block may claim.
func Parse(r io.ReaderAt, size int64) (*Log, error) {
	var sb [superSize]byte
	if _, err := r.ReadAt(sb[:], 0); err != nil {
		return nil, fmt.Errorf("lwlog: read the super block: %w", err)
	}
	magic, version := binary.LittleEndian.Uint64(sb[0:]), binary.LittleEndian.Uint64(sb[8:])
	count, ss := binary.LittleEndian.Uint64(sb[16:]), int64(binary.LittleEndian.Uint32(sb[24:]))
	if magic != Magic {
		return nil, fmt.Errorf("%w: magic %#x", ErrFormat, magic)
	}
	if version != Version {
		return nil, fmt.Errorf("%w: version %d", ErrFormat, version)
	}
	if ss < minSectorSize || ss > maxSectorSize || bits.OnesCount64(uint64(ss)) != 1 {
		return nil, fmt.Errorf("%w: sector size %d", ErrFormat, ss)
	}
	// Every entry takes at least one block after the super block's.
	if size > 0 && count > uint64(size/ss) { // #nosec G115 -- size and ss are both positive here
		return nil, fmt.Errorf("%w: %d entries in %d bytes", ErrFormat, count, size)
	}
	l := &Log{r: r, SectorSize: ss, Entries: make([]Entry, 0, count)}
	hdr := make([]byte, ss)
	pos := ss
	for i := uint64(0); i < count; i++ {
		if size > 0 && pos+ss > size {
			return nil, fmt.Errorf("%w: entry %d is past the end of the log", ErrFormat, i)
		}
		if _, err := r.ReadAt(hdr, pos); err != nil {
			return nil, fmt.Errorf("lwlog: read entry %d: %w", i, err)
		}
		e := Entry{Index: int(i), Sector: binary.LittleEndian.Uint64(hdr[0:]), Sectors: binary.LittleEndian.Uint64(hdr[8:]),
			Flags: binary.LittleEndian.Uint64(hdr[16:]), dataOff: pos + ss}
		dataLen := binary.LittleEndian.Uint64(hdr[24:])
		if e.Sectors > uint64(1<<40)/uint64(ss) {
			return nil, fmt.Errorf("%w: entry %d writes %d sectors", ErrFormat, i, e.Sectors)
		}
		if e.IsMark() {
			if dataLen > uint64(ss-headerSize) {
				return nil, fmt.Errorf("%w: entry %d: mark of %d bytes", ErrFormat, i, dataLen)
			}
			e.Mark = string(hdr[headerSize : headerSize+dataLen])
		}
		pos += ss
		if !e.IsDiscard() && !e.IsMark() {
			pos += int64(e.Sectors) * ss // #nosec G115 -- bounded above
		}
		l.Entries = append(l.Entries, e)
	}
	return l, nil
}

// Offset is the device offset, in bytes, e writes at.
func (l *Log) Offset(e Entry) int64 { return int64(e.Sector) * l.SectorSize } // #nosec G115 -- bounded at parse

// Len is the number of bytes e writes.
func (l *Log) Len(e Entry) int64 { return int64(e.Sectors) * l.SectorSize } // #nosec G115 -- bounded at parse

// Data returns the bytes e writes: its logged data, or zeros for a discard.
func (l *Log) Data(e Entry) ([]byte, error) {
	b := make([]byte, l.Len(e))
	if e.IsDiscard() || len(b) == 0 {
		return b, nil
	}
	if _, err := l.r.ReadAt(b, e.dataOff); err != nil {
		return nil, fmt.Errorf("lwlog: read the data of entry %d: %w", e.Index, err)
	}
	return b, nil
}

// DeviceSize is the smallest device size, in bytes, that holds every write
// of the log.
func (l *Log) DeviceSize() int64 {
	var max int64
	for _, e := range l.Entries {
		if e.IsWrite() {
			if end := l.Offset(e) + l.Len(e); end > max {
				max = end
			}
		}
	}
	return max
}

// Marks returns the log's marks in log order.
func (l *Log) Marks() []Mark {
	var out []Mark
	for _, e := range l.Entries {
		if e.IsMark() {
			out = append(out, Mark{Index: e.Index, Text: e.Mark})
		}
	}
	return out
}

// FindMark returns the index of the first mark whose text is text.
func (l *Log) FindMark(text string) (int, bool) {
	for _, e := range l.Entries {
		if e.IsMark() && e.Mark == text {
			return e.Index, true
		}
	}
	return 0, false
}

// apply writes the first n bytes of e (all of it when n < 0) to w.
func (l *Log) apply(w io.WriterAt, e Entry, n int64) error {
	d, err := l.Data(e)
	if err != nil {
		return err
	}
	if n >= 0 && n < int64(len(d)) {
		d = d[:n]
	}
	if _, err := w.WriteAt(d, l.Offset(e)); err != nil {
		return fmt.Errorf("lwlog: apply entry %d: %w", e.Index, err)
	}
	return nil
}

// ApplyPrefix writes every write with an index in [from, to) to w, in log
// order: with from 0, w then holds the device as it was after the first to
// entries completed with nothing lost.
func (l *Log) ApplyPrefix(w io.WriterAt, from, to int) error {
	if from < 0 || to > len(l.Entries) || from > to {
		return fmt.Errorf("lwlog: entries [%d, %d) of %d", from, to, len(l.Entries))
	}
	for _, e := range l.Entries[from:to] {
		if e.IsWrite() {
			if err := l.apply(w, e, -1); err != nil {
				return err
			}
		}
	}
	return nil
}
