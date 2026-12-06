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

// Cross-check point kinds.
const (
	// PointMark: the image before a mark, compared with replay-log
	// --end-mark.
	PointMark = "mark"
	// PointBarrier: the image of the "none" state of a FLUSH without its FUA
	// writes (the entries before the previous FLUSH), compared with
	// replay-log replaying the entries before the previous FLUSH.
	PointBarrier = "barrier"
)

// CheckPoint is one point where the guest compares this package's image
// with the image the replay-log tool writes.
type CheckPoint struct {
	// Kind is PointMark or PointBarrier.
	Kind string `json:"kind"`
	// Entry is the mark's or the FLUSH's index.
	Entry int `json:"entry"`
	// Mark is the mark's text (PointMark).
	Mark string `json:"mark,omitempty"`
	// Upto is the number of leading entries both images replay: the mark's
	// index, or the previous FLUSH's index (Start when there is none).
	Upto int `json:"upto"`
	// FUA reports a FLUSH window with FUA writes: its "none" state keeps
	// them, so it differs from the compared prefix by exactly those writes.
	FUA bool `json:"fua,omitempty"`
}

// CheckPoints returns the cross-check points of d: every mark and every
// FLUSH in its replay range, in log order.
func (d *Device) CheckPoints() []CheckPoint {
	var out []CheckPoint
	for _, e := range d.Log.Entries[d.Start:d.End] {
		switch {
		case e.IsMark():
			out = append(out, CheckPoint{Kind: PointMark, Entry: e.Index, Mark: e.Mark, Upto: e.Index})
		case e.IsFlush() && e.Index > d.Start:
			b := d.barrierBefore(e.Index)
			fua, _ := d.writesIn(b, e.Index)
			out = append(out, CheckPoint{Kind: PointBarrier, Entry: e.Index, Upto: b, FUA: len(fua) > 0})
		}
	}
	return out
}
