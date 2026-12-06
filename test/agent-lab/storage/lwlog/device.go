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
	"fmt"
	"io"
	"sort"
)

// Device is one log with its replay range: crash points run from the start
// mark to the end mark (or the end of the log). Everything before the start
// mark is the durable base.
type Device struct {
	// Name names the device in states and results (for example "j" or
	// "p").
	Name string
	// Log is the device's log.
	Log *Log
	// Start is the start mark's index.
	Start int
	// End is the last crash point: the end mark's index, or the number of
	// entries.
	End int
	// Marks are the marks in [Start, End], the start mark first.
	Marks []Mark
	// flushes are the indices of the FLUSH entries in (Start, End).
	flushes []int
	// lastWrite[i] is the index of the last write before entry i, or -1.
	lastWrite []int
	// lastFUA[i] is the index of the last FUA write before entry i, or -1.
	lastFUA []int
	// after[i] is, for write i, the last mark it surely happened after
	// (-1: none); see NewDevice.
	after []int
	// afterMax[i] is the largest after[] of the writes before entry i.
	afterMax []int
	// inFlight is DeviceOptions.InFlightMarks.
	inFlight int
}

// DefaultInFlightMarks is the default DeviceOptions.InFlightMarks.
const DefaultInFlightMarks = 1

// DeviceOptions configures NewDeviceWith.
type DeviceOptions struct {
	// InFlightMarks is the model's one timing heuristic: how many marks may
	// be logged while one I/O (a write, or a FLUSH) is in flight, between its
	// submission and its completion. A write then counts as surely
	// following only the marks logged that many marks before the entry that
	// bounds its submission, and a FLUSH's crash window also takes in the
	// writes of the next batch (they may have completed while it was in
	// flight). 0 trusts every entry's position to the mark.
	InFlightMarks int
}

// NewDevice returns the device of log l between the marks start and end
// (an empty end runs to the end of the log), with DefaultInFlightMarks.
func NewDevice(name string, l *Log, start, end string) (*Device, error) {
	return NewDeviceWith(name, l, start, end, DeviceOptions{InFlightMarks: DefaultInFlightMarks})
}

// NewDeviceWith is NewDevice with options.
func NewDeviceWith(name string, l *Log, start, end string, o DeviceOptions) (*Device, error) {
	if o.InFlightMarks < 0 {
		return nil, fmt.Errorf("lwlog: device %s: in-flight marks %d", name, o.InFlightMarks)
	}
	si, ok := l.FindMark(start)
	if !ok {
		return nil, fmt.Errorf("lwlog: device %s: no start mark %q", name, start)
	}
	d := &Device{Name: name, Log: l, Start: si, End: len(l.Entries), inFlight: o.InFlightMarks}
	if end != "" {
		ei, ok := l.FindMark(end)
		if !ok || ei < si {
			return nil, fmt.Errorf("lwlog: device %s: no end mark %q after the start mark", name, end)
		}
		d.End = ei
	}
	for _, e := range l.Entries[si:d.End] {
		if e.IsMark() {
			d.Marks = append(d.Marks, Mark{Index: e.Index, Text: e.Mark})
		}
		if e.IsFlush() && e.Index > si {
			d.flushes = append(d.flushes, e.Index)
		}
	}
	n := len(l.Entries)
	d.lastWrite, d.lastFUA = make([]int, n+1), make([]int, n+1)
	d.after, d.afterMax = make([]int, n), make([]int, n+1)
	d.lastWrite[0], d.lastFUA[0], d.afterMax[0] = -1, -1, -1
	for i, e := range l.Entries {
		d.lastWrite[i+1], d.lastFUA[i+1], d.afterMax[i+1] = d.lastWrite[i], d.lastFUA[i], d.afterMax[i]
		d.after[i] = -1
		if !e.IsWrite() {
			continue
		}
		d.lastWrite[i+1] = i
		switch {
		case i < si:
			// The base: before every mark.
		case e.IsFUA():
			// Logged when it completed, but it may have been in flight
			// across the InFlightMarks marks before it.
			d.lastFUA[i+1] = i
			d.after[i] = max(d.markBefore(i)-d.inFlight, -1)
		default:
			// A write that is not FUA is logged only with the next FLUSH, in
			// one batch just before it, while marks are logged at once: it
			// completed after the previous FLUSH was submitted, at any time
			// relative to the marks logged since. The previous FLUSH entry
			// is logged when that FLUSH completed, and the FLUSH may have
			// been in flight across InFlightMarks marks before that.
			d.after[i] = max(d.markBefore(d.barrierBefore(i))-d.inFlight, -1)
		}
		d.afterMax[i+1] = max(d.afterMax[i], d.after[i])
	}
	return d, nil
}

// markBefore is the last mark logged before entry i, or -1.
func (d *Device) markBefore(i int) int {
	return sort.Search(len(d.Marks), func(k int) bool { return d.Marks[k].Index >= i }) - 1
}

// barrierBefore is the durable horizon of crash point c: the index of the
// last FLUSH before c, or Start when there is none. Every write before it is
// durable at c.
func (d *Device) barrierBefore(c int) int {
	i := sort.SearchInts(d.flushes, c) // first flush >= c
	if i == 0 {
		return d.Start
	}
	return d.flushes[i-1]
}

// writesIn returns the writes with an index in [from, to), split into the
// FUA writes and the volatile ones.
func (d *Device) writesIn(from, to int) (fua, volatile []int) {
	for _, e := range d.Log.Entries[from:to] {
		switch {
		case e.IsFUA():
			fua = append(fua, e.Index)
		case e.IsWrite():
			volatile = append(volatile, e.Index)
		}
	}
	return fua, volatile
}

// State is one crash state of a device: the writes that survived a power
// loss at a crash point.
type State struct {
	// Device is the device's name.
	Device string `json:"device"`
	// ID numbers the device's states from 0.
	ID int `json:"id"`
	// Kind is how the state was chosen (Kind* constants).
	Kind string `json:"kind"`
	// At is the crash point: the entries before it completed.
	At int `json:"at"`
	// Upto: every write before it survived.
	Upto int `json:"upto"`
	// Extra are the further writes that survived, ascending, all at or
	// after Upto.
	Extra []int `json:"extra,omitempty"`
	// Torn is a write that survived in part.
	Torn *Tear `json:"torn,omitempty"`
	// Window is the number of volatile writes the state chose from.
	Window int `json:"window,omitempty"`
	// Seed is the seed of a state drawn at random.
	Seed uint64 `json:"seed,omitempty"`
}

// Tear is a write that survived in part: its first Bytes bytes.
type Tear struct {
	// Entry is the write's index.
	Entry int `json:"entry"`
	// Bytes is the number of leading bytes that survived.
	Bytes int64 `json:"bytes"`
}

// inExtra reports whether write i is in s.Extra.
func (s *State) inExtra(i int) bool {
	j := sort.SearchInts(s.Extra, i)
	return j < len(s.Extra) && s.Extra[j] == i
}

// Applies reports whether write i survived whole in s.
func (s *State) Applies(i int) bool {
	if s.Torn != nil && s.Torn.Entry == i {
		return false
	}
	return i < s.Upto || s.inExtra(i)
}

// maxApplied is the index of the last write that survived in s, at least in
// part, or -1.
func (d *Device) maxApplied(s *State) int {
	m := d.lastWrite[s.Upto]
	if n := len(s.Extra); n > 0 && s.Extra[n-1] > m {
		m = s.Extra[n-1]
	}
	if s.Torn != nil && s.Torn.Entry > m {
		m = s.Torn.Entry
	}
	return m
}

// PastMark is the last mark k such that s holds a write that surely happened
// after mark k was logged (-1 when there is none): the device's state is past
// k. Log position is not time for a write that is not FUA (it is logged with
// the next FLUSH), so each write counts from the mark it surely followed
// (see NewDevice), never from its log position.
func (d *Device) PastMark(s *State) int {
	m := d.afterMax[s.Upto]
	for _, i := range s.Extra {
		m = max(m, d.after[i])
	}
	if s.Torn != nil {
		m = max(m, d.after[s.Torn.Entry])
	}
	return m
}

// CrashMark is the last mark that surely preceded the power loss of s: the
// last mark logged before the last entry of s that is logged when it
// completes and that s holds as completed (a FLUSH before Upto, or a FUA
// write it keeps). The start mark always precedes it. Writes that are not
// FUA prove nothing about time.
func (d *Device) CrashMark(s *State) int {
	anchor := -1
	if f := d.barrierBefore(s.Upto); f > d.Start && f < s.Upto {
		anchor = f
	}
	anchor = max(anchor, d.lastFUA[s.Upto])
	for _, i := range s.Extra {
		if d.Log.Entries[i].IsFUA() {
			anchor = max(anchor, i)
		}
	}
	return max(d.markBefore(anchor), min(0, len(d.Marks)-1))
}

// ContainsDurableAt reports whether s holds, whole, every write that was
// durable when mark k was logged.
func (d *Device) ContainsDurableAt(s *State, k int) bool {
	if k < 0 {
		return true
	}
	m := d.Marks[k].Index
	bb := d.barrierBefore(m)
	for i := s.Upto; i < bb; i++ {
		if d.Log.Entries[i].IsWrite() && !s.Applies(i) {
			return false
		}
	}
	if s.Torn != nil && s.Torn.Entry < bb {
		return false
	}
	fua, _ := d.writesIn(bb, m)
	for _, i := range fua {
		if !s.Applies(i) {
			return false
		}
	}
	return true
}

// MaxContained is the last mark k for which s holds every write durable at
// k (-1 for none). Durable sets only grow from mark to mark, so s holds the
// durable writes of every mark up to it and of none after it.
func (d *Device) MaxContained(s *State) int {
	return sort.Search(len(d.Marks), func(k int) bool { return !d.ContainsDurableAt(s, k) }) - 1
}

// Apply writes the writes that survived in s to w, in log order, assuming w
// already holds the device after the first assume entries with nothing lost
// (assume 0: an empty device; assume Start: the base). assume may not exceed
// s.Upto.
func (d *Device) Apply(w io.WriterAt, s *State, assume int) error {
	if assume < 0 || assume > s.Upto {
		return fmt.Errorf("lwlog: state %s/%d: the target holds %d entries, the state keeps only %d", s.Device, s.ID, assume, s.Upto)
	}
	last := d.maxApplied(s)
	for i := assume; i <= last; i++ {
		e := d.Log.Entries[i]
		if !e.IsWrite() {
			continue
		}
		switch {
		case s.Torn != nil && s.Torn.Entry == i:
			if err := d.Log.apply(w, e, s.Torn.Bytes); err != nil {
				return err
			}
		case s.Applies(i):
			if err := d.Log.apply(w, e, -1); err != nil {
				return err
			}
		}
	}
	return nil
}
