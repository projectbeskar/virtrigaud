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

package lwlog_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/lwlog"
)

const ss = 512

// block is one sector filled with b.
func block(b byte, sectors int) []byte { return bytes.Repeat([]byte{b}, ss*sectors) }

// parse builds and parses the log of b.
func parse(t *testing.T, b *lwlog.Builder) *lwlog.Log {
	t.Helper()
	raw, err := b.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	l, err := lwlog.Parse(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// device is the device of b between the marks "start" and end, with no
// in-flight allowance: the tests of the log model itself trust every entry's
// position to the mark (TestInFlightAllowance covers the allowance).
func device(t *testing.T, name string, b *lwlog.Builder, end string) *lwlog.Device {
	t.Helper()
	d, err := lwlog.NewDeviceWith(name, parse(t, b), "start", end, lwlog.DeviceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// mem is an in-memory device.
type mem struct{ b []byte }

func (m *mem) WriteAt(p []byte, off int64) (int, error) {
	if end := int(off) + len(p); end > len(m.b) {
		m.b = append(m.b, make([]byte, end-len(m.b))...)
	}
	return copy(m.b[off:], p), nil
}

// image is the bytes of state s of d, padded to size.
func image(t *testing.T, d *lwlog.Device, s *lwlog.State, size int) []byte {
	t.Helper()
	m := &mem{b: make([]byte, size)}
	if err := d.Apply(m, s, 0); err != nil {
		t.Fatal(err)
	}
	return m.b
}

func TestParseReadsEveryEntryKind(t *testing.T) {
	b := lwlog.NewBuilder(ss).Mark("start").Write(2, block('a', 2), 0).Discard(8, 1).Flush().
		Write(1, block('b', 1), lwlog.FlagFUA).Write(0, block('c', 1), lwlog.FlagFlush|lwlog.FlagFUA).Mark("end")
	l := parse(t, b)
	if len(l.Entries) != 7 || l.SectorSize != ss {
		t.Fatalf("%d entries, sector size %d", len(l.Entries), l.SectorSize)
	}
	e := l.Entries
	if !e[0].IsMark() || e[0].Mark != "start" || e[0].IsWrite() || !e[6].IsMark() || e[6].Mark != "end" {
		t.Fatalf("marks %+v %+v", e[0], e[6])
	}
	if !e[1].IsWrite() || e[1].Sector != 2 || e[1].Sectors != 2 || e[1].IsFUA() || e[1].IsFlush() {
		t.Fatalf("write %+v", e[1])
	}
	if d, err := l.Data(e[1]); err != nil || !bytes.Equal(d, block('a', 2)) {
		t.Fatalf("data %q %v", d, err)
	}
	if !e[2].IsDiscard() || !e[2].IsWrite() {
		t.Fatalf("discard %+v", e[2])
	}
	if d, err := l.Data(e[2]); err != nil || !bytes.Equal(d, make([]byte, ss)) {
		t.Fatalf("discard data %v", err)
	}
	if !e[3].IsFlush() || e[3].IsWrite() || !e[4].IsFUA() || !e[5].IsFUA() || !e[5].IsFlush() {
		t.Fatalf("flush/fua %+v %+v %+v", e[3], e[4], e[5])
	}
	if d, err := l.Data(e[5]); err != nil || !bytes.Equal(d, block('c', 1)) {
		t.Fatalf("entry after a discard is misplaced: %q %v", d, err)
	}
	if l.DeviceSize() != 9*ss {
		t.Fatalf("device size %d", l.DeviceSize())
	}
	if got := l.Marks(); len(got) != 2 || got[1] != (lwlog.Mark{Index: 6, Text: "end"}) {
		t.Fatalf("marks %+v", got)
	}
}

func TestParseRefusesAForeignOrTruncatedLog(t *testing.T) {
	raw, err := lwlog.NewBuilder(ss).Mark("start").Write(0, block('a', 4), 0).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func([]byte) []byte{
		"magic":       func(b []byte) []byte { b[0] ^= 1; return b },
		"version":     func(b []byte) []byte { binary.LittleEndian.PutUint64(b[8:], 2); return b },
		"sector size": func(b []byte) []byte { binary.LittleEndian.PutUint32(b[24:], 1000); return b },
		"count":       func(b []byte) []byte { binary.LittleEndian.PutUint64(b[16:], 1<<40); return b },
		"truncated":   func(b []byte) []byte { binary.LittleEndian.PutUint64(b[16:], 3); return b[:3*ss] },
	} {
		b := edit(append([]byte(nil), raw...))
		if _, err := lwlog.Parse(bytes.NewReader(b), int64(len(b))); err == nil {
			t.Errorf("%s: parsed", name)
		} else if name != "truncated" && !errors.Is(err, lwlog.ErrFormat) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := lwlog.NewBuilder(ss).Write(0, []byte("short"), 0).Bytes(); err == nil {
		t.Error("a write of a partial sector was built")
	}
}

// smallLog is the log the counting tests use:
//
//	0 mark start   1 W s0   2 W s1   3 FLUSH   4 W s2 FUA   5 W s3
//	6 W s4..s19 (8 KiB)   7 FLUSH   8 mark end
func smallLog() *lwlog.Builder {
	return lwlog.NewBuilder(ss).Mark("start").Write(0, block('a', 1), 0).Write(1, block('b', 1), 0).Flush().
		Write(2, block('c', 1), lwlog.FlagFUA).Write(3, block('d', 1), 0).Write(4, block('e', 16), 0).Flush().Mark("end")
}

func TestEnumerateCountsAKnownLog(t *testing.T) {
	d := device(t, "p", smallLog(), "")
	states, err := lwlog.Enumerate(d, lwlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for i, s := range states {
		if s.ID != i || s.Device != "p" {
			t.Fatalf("state %d numbered %s/%d", i, s.Device, s.ID)
		}
		kinds[s.Kind]++
	}
	// 10 prefixes (crash points 0..9); FLUSH 3: none + 2 drops; FLUSH 7:
	// none + 2 drops + one tear per unit of the 8 KiB write, and, for a
	// crash before its FUA write at 4 completed, none + 2 drops without it.
	want := map[string]int{lwlog.KindPrefix: 10, lwlog.KindNone: 2, lwlog.KindDrop: 4, "torn-4096": 1, "torn-512": 1,
		lwlog.KindFUANone: 1, lwlog.KindFUADrop: 2}
	if !reflect.DeepEqual(kinds, want) || len(states) != 21 {
		t.Fatalf("kinds %v (%d states), want %v", kinds, len(states), want)
	}
	var none7 *lwlog.State
	for i := range states {
		if states[i].Kind == lwlog.KindNone && states[i].At == 7 {
			none7 = &states[i]
		}
	}
	if none7 == nil || none7.Upto != 3 || !reflect.DeepEqual(none7.Extra, []int{4}) || none7.Window != 2 {
		t.Fatalf("none at 7: %+v", none7)
	}
	// The none state keeps the durable writes and the FUA write only.
	img := image(t, d, none7, 20*ss)
	if !bytes.Equal(img[:3*ss], append(append(block('a', 1), block('b', 1)...), block('c', 1)...)) ||
		!bytes.Equal(img[3*ss:], make([]byte, 17*ss)) {
		t.Fatal("none image")
	}
	for _, s := range states {
		if s.Torn == nil {
			continue
		}
		if s.Torn.Entry != 6 || s.Torn.Bytes <= 0 || s.Torn.Bytes >= 16*ss || s.Torn.Bytes%512 != 0 || s.Seed == 0 {
			t.Fatalf("tear %+v", s)
		}
		if s.Kind == "torn-4096" && s.Torn.Bytes != 4096 {
			t.Fatalf("a 4 KiB tear of 8 KiB keeps %d bytes", s.Torn.Bytes)
		}
		img := image(t, d, &s, 20*ss)
		n := int(s.Torn.Bytes)
		if !bytes.Equal(img[4*ss:4*ss+n], bytes.Repeat([]byte{'e'}, n)) || !bytes.Equal(img[4*ss+n:], make([]byte, 16*ss-n)) {
			t.Fatalf("torn image of %+v", s)
		}
		if !bytes.Equal(img[3*ss:4*ss], block('d', 1)) {
			t.Fatal("a tear dropped another write of the window")
		}
	}
}

func TestFUAPartsCombineWithVolatileSubsets(t *testing.T) {
	// The kernel's shape: FUA writes are logged when they complete, the
	// other writes in one batch just before the FLUSH that follows them.
	//
	//	0 mark start  1 FUA a  2 FUA b  3 W c  4 W d  5 FLUSH
	b := lwlog.NewBuilder(ss).Mark("start").Write(0, block('a', 1), lwlog.FlagFUA).Write(1, block('b', 1), lwlog.FlagFUA).
		Write(2, block('c', 1), 0).Write(3, block('d', 1), 0).Flush()
	d := device(t, "j", b, "")
	states, err := lwlog.Enumerate(d, lwlog.Options{NoPrefix: true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][][]int{}
	for _, s := range states {
		key := s.Kind + "@" + string(rune('0'+s.At))
		got[key] = append(got[key], s.Extra)
		if s.Upto != 0 {
			t.Fatalf("state %+v keeps a prefix", s)
		}
	}
	want := map[string][][]int{
		// Both FUA writes completed, any subset of the batch.
		lwlog.KindNone + "@5": {{1, 2}},
		lwlog.KindDrop + "@5": {{1, 2, 4}, {1, 2, 3}},
		// No FUA write completed yet, then only the first: the batch's
		// writes may still have completed (their log position says nothing).
		lwlog.KindFUANone + "@1": {nil},
		lwlog.KindFUADrop + "@1": {{4}, {3}},
		lwlog.KindFUANone + "@2": {{1}},
		lwlog.KindFUADrop + "@2": {{1, 4}, {1, 3}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FUA states\n got %v\nwant %v", got, want)
	}
}

func TestRandomSubsetsAreSeededAndRecorded(t *testing.T) {
	b := lwlog.NewBuilder(ss).Mark("start")
	for i := 0; i < 20; i++ {
		b.Write(uint64(i), block(byte('a'+i), 1), 0)
	}
	b.Flush()
	d := device(t, "p", b, "")
	run := func(seed uint64) []lwlog.State {
		st, err := lwlog.Enumerate(d, lwlog.Options{Seed: seed, NoPrefix: true, RandomSubsets: 5})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	a, again, other := run(7), run(7), run(8)
	if !reflect.DeepEqual(a, again) {
		t.Fatal("the same seed enumerated other states")
	}
	n := 0
	for _, s := range a {
		switch s.Kind {
		case lwlog.KindRandom:
			n++
			if s.Seed == 0 || s.Window != 20 {
				t.Fatalf("random state %+v", s)
			}
		case lwlog.KindDrop:
			t.Fatal("a window of 20 got single drops")
		}
	}
	if n != 5 {
		t.Fatalf("%d random states", n)
	}
	if reflect.DeepEqual(a, other) {
		t.Fatal("another seed enumerated the same states")
	}
}

// twoDevices is a recording of a state directory device (j) and a pool
// device (p) with the same marks:
//
//	j: 0 start  1 W j1  2 FLUSH  3 m1  4 W j2  5 FLUSH  6 m2
//	p: 0 start  1 W p1  2 m1  3 W p2  4 FLUSH  5 m2  6 W p3
//
// p1 is not durable at m1 (no FLUSH before it), j1 is.
func twoDevices(t *testing.T) *lwlog.Topology {
	j := lwlog.NewBuilder(ss).Mark("start").Write(0, block('j', 1), 0).Flush().Mark("m1").Write(1, block('k', 1), 0).Flush().Mark("m2")
	p := lwlog.NewBuilder(ss).Mark("start").Write(0, block('p', 1), 0).Mark("m1").Write(1, block('q', 1), 0).Flush().Mark("m2").
		Write(2, block('r', 1), 0)
	top, err := lwlog.NewTopology(device(t, "j", j, ""), device(t, "p", p, ""))
	if err != nil {
		t.Fatal(err)
	}
	return top
}

func TestMarksConstrainTheCrossProduct(t *testing.T) {
	top := twoDevices(t)
	prefix := func(d string, c int) *lwlog.State {
		return &lwlog.State{Device: d, Kind: lwlog.KindPrefix, At: c, Upto: c}
	}
	// j holding j2 (past m1) needs every p write durable at m1: none (p1
	// was not flushed), so any p state goes.
	for c := 0; c <= 7; c++ {
		if !top.Compatible(prefix("j", 5), prefix("p", c)) {
			t.Errorf("j past m1 refused p prefix %d", c)
		}
	}
	// p2 is logged after m1 but is not FUA: it may have completed before
	// m1, so p holding it needs nothing of j.
	if !top.Compatible(prefix("j", 1), prefix("p", 4)) {
		t.Error("p holding p2 (not surely after m1) refused j without j1")
	}
	// p holding its FLUSH at 4 (completed after m1 was logged) crashed
	// after m1: j must hold j1 (durable at m1 on j).
	if top.Compatible(prefix("j", 1), prefix("p", 5)) || !top.Compatible(prefix("j", 2), prefix("p", 5)) {
		t.Error("the m1 crash constraint")
	}
	// p3 surely followed m1 only (the FLUSH before it was logged after
	// m1): j needs j1, not j2.
	if top.Compatible(prefix("j", 1), prefix("p", 7)) || !top.Compatible(prefix("j", 4), prefix("p", 7)) {
		t.Error("the p3 constraint")
	}
	// The "none" state of p's FLUSH at 4 keeps neither p1 nor p2. j's
	// prefix 7 crashed after m1, and no p write was durable at m1, so the
	// two go together.
	pNone := &lwlog.State{Device: "p", Kind: lwlog.KindNone, At: 4, Upto: 0}
	if !top.Compatible(prefix("j", 7), pNone) {
		t.Error("j past m1 only refused p's none state")
	}
	// j2 followed the FLUSH at 2 only, which came after the start mark.
	if top.A.PastMark(prefix("j", 7)) != 0 {
		t.Errorf("j prefix 7 past mark %d, want 0", top.A.PastMark(prefix("j", 7)))
	}
	if top.CrashMark(prefix("j", 2), prefix("p", 6)) != 1 || top.CrashMark(prefix("j", 0), prefix("p", 0)) != 0 {
		t.Errorf("crash marks %d %d", top.CrashMark(prefix("j", 2), prefix("p", 6)), top.CrashMark(prefix("j", 0), prefix("p", 0)))
	}

	js, err := lwlog.Enumerate(top.A, lwlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := lwlog.Enumerate(top.B, lwlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	all, err := top.Cross(js, ps, lwlog.CrossOptions{Exhaustive: true})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for i := range js {
		for k := range ps {
			if top.Compatible(&js[i], &ps[k]) {
				n++
			}
		}
	}
	if len(all) != n || n == 0 || n == len(js)*len(ps) {
		t.Fatalf("exhaustive %d pairs, %d compatible of %d", len(all), n, len(js)*len(ps))
	}
	cover, err := top.Cross(js, ps, lwlog.CrossOptions{Seed: 3, Random: 5})
	if err != nil {
		t.Fatal(err)
	}
	seenA, seenB := map[int]bool{}, map[int]bool{}
	for _, p := range cover {
		if !top.Compatible(&js[p.A], &ps[p.B]) {
			t.Fatalf("pair %+v is not compatible", p)
		}
		seenA[p.A], seenB[p.B] = true, true
	}
	if len(seenA) != len(js) || len(seenB) != len(ps) {
		t.Fatalf("covering pairs miss states: %d/%d, %d/%d", len(seenA), len(js), len(seenB), len(ps))
	}
	again, _ := top.Cross(js, ps, lwlog.CrossOptions{Seed: 3, Random: 5})
	if !reflect.DeepEqual(cover, again) {
		t.Fatal("the same seed chose other pairs")
	}
}

func TestTopologyRefusesMismatchedMarks(t *testing.T) {
	a := device(t, "j", lwlog.NewBuilder(ss).Mark("start").Mark("x"), "")
	b := device(t, "p", lwlog.NewBuilder(ss).Mark("start").Mark("y"), "")
	if _, err := lwlog.NewTopology(a, b); err == nil || !strings.Contains(err.Error(), "mark 1") {
		t.Fatalf("err %v", err)
	}
	c := device(t, "p", lwlog.NewBuilder(ss).Mark("start"), "")
	if _, err := lwlog.NewTopology(a, c); err == nil {
		t.Fatal("different mark counts accepted")
	}
}

func TestApplyOnTheBaseEqualsApplyFromEmpty(t *testing.T) {
	b := lwlog.NewBuilder(ss).Write(0, block('z', 4), 0).Flush().Mark("start").Write(1, block('a', 1), 0).
		Write(2, block('b', 2), lwlog.FlagFUA).Flush().Write(1, block('c', 1), 0).Mark("end").Write(3, block('x', 1), 0)
	d := device(t, "p", b, "end")
	if d.Start != 2 || d.End != 7 {
		t.Fatalf("range %d..%d", d.Start, d.End)
	}
	states, err := lwlog.Enumerate(d, lwlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range states {
		s := &states[i]
		if s.At > d.End {
			t.Fatalf("state past the end mark: %+v", s)
		}
		want := image(t, d, s, 8*ss)
		base := &mem{b: make([]byte, 8*ss)}
		if err := d.Log.ApplyPrefix(base, 0, d.Start); err != nil {
			t.Fatal(err)
		}
		if err := d.Apply(base, s, d.Start); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(base.b, want) {
			t.Fatalf("state %+v: base+apply differs", s)
		}
		if !bytes.Equal(want[:ss], block('z', 1)) {
			t.Fatalf("state %+v lost the base", s)
		}
	}
	// The overwrite order is the log's: prefix 7 shows c over a.
	img := image(t, d, &lwlog.State{Upto: 7, At: 7}, 8*ss)
	if !bytes.Equal(img[ss:2*ss], block('c', 1)) {
		t.Fatal("overwrite order")
	}
	if err := d.Apply(&mem{}, &lwlog.State{Upto: 3}, 4); err == nil {
		t.Fatal("applied over a target that holds more than the state keeps")
	}
}

func TestCheckPointsListMarksAndBarriers(t *testing.T) {
	d := device(t, "p", smallLog(), "")
	got := d.CheckPoints()
	want := []lwlog.CheckPoint{
		{Kind: lwlog.PointMark, Entry: 0, Mark: "start", Upto: 0},
		{Kind: lwlog.PointBarrier, Entry: 3, Upto: 0},
		{Kind: lwlog.PointBarrier, Entry: 7, Upto: 3, FUA: true},
		{Kind: lwlog.PointMark, Entry: 8, Mark: "end", Upto: 8},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("points\n got %+v\nwant %+v", got, want)
	}
}

// The kernel logs a write that is not FUA only with the next FLUSH, after
// marks issued while it had already completed. A state holding such a write
// must not be taken as past those marks: the real state where the write
// completed before the mark, and the other device had not yet made its
// durable write, is generated.
//
//	j: 0 start  1 FLUSH (P)  2 m1  3 W w (logged with F)  4 FLUSH (F)  5 m2
//	p: 0 start  1 W x  2 FLUSH  3 m1  4 m2
func TestBatchedWritesDoNotExcludeRealStates(t *testing.T) {
	j := lwlog.NewBuilder(ss).Mark("start").Flush().Mark("m1").Write(0, block('w', 1), 0).Flush().Mark("m2")
	p := lwlog.NewBuilder(ss).Mark("start").Write(0, block('x', 1), 0).Flush().Mark("m1").Mark("m2")
	top, err := lwlog.NewTopology(device(t, "j", j, ""), device(t, "p", p, ""))
	if err != nil {
		t.Fatal(err)
	}
	withW := &lwlog.State{Device: "j", Kind: lwlog.KindPrefix, At: 4, Upto: 4} // w, F not completed
	noX := &lwlog.State{Device: "p", Kind: lwlog.KindPrefix, At: 1, Upto: 1}
	if top.A.PastMark(withW) != 0 {
		t.Fatalf("w past mark %d, want 0 (it may precede m1)", top.A.PastMark(withW))
	}
	if !top.Compatible(withW, noX) {
		t.Fatal("the real state (w completed before m1, x not yet written) is excluded")
	}
	js, _ := lwlog.Enumerate(top.A, lwlog.Options{})
	ps, _ := lwlog.Enumerate(top.B, lwlog.Options{})
	all, err := top.Cross(js, ps, lwlog.CrossOptions{Exhaustive: true})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, pr := range all {
		a, b := js[pr.A], ps[pr.B]
		found = found || (a.Applies(3) && a.Upto <= 4 && !b.Applies(1))
	}
	if !found {
		t.Fatal("no generated pair holds w without x")
	}
	// Once F completed (logged after m1), the crash followed m1: x must be
	// there.
	withF := &lwlog.State{Device: "j", Kind: lwlog.KindPrefix, At: 5, Upto: 5}
	if top.Compatible(withF, noX) {
		t.Fatal("a crash after m1 without p's write durable at m1")
	}
}

// A pair is refused when one state's crash mark needs a write the other
// state lacks, even if neither state holds anything past a mark: here j
// holds no write at all but crashed after m2.
//
//	j: 0 start  1 FLUSH  2 m1  3 FLUSH  4 m2  5 FLUSH
//	p: 0 start  1 W x  2 FLUSH  3 m1  4 m2
func TestCrashMarkConstrainsTheOtherDevice(t *testing.T) {
	j := lwlog.NewBuilder(ss).Mark("start").Flush().Mark("m1").Flush().Mark("m2").Flush()
	p := lwlog.NewBuilder(ss).Mark("start").Write(0, block('x', 1), 0).Flush().Mark("m1").Mark("m2")
	top, err := lwlog.NewTopology(device(t, "j", j, ""), device(t, "p", p, ""))
	if err != nil {
		t.Fatal(err)
	}
	late := &lwlog.State{Device: "j", Kind: lwlog.KindPrefix, At: 6, Upto: 6}
	noX := &lwlog.State{Device: "p", Kind: lwlog.KindPrefix, At: 1, Upto: 1}
	withX := &lwlog.State{Device: "p", Kind: lwlog.KindPrefix, At: 3, Upto: 3}
	if top.A.PastMark(late) != -1 || top.A.CrashMark(late) != 2 {
		t.Fatalf("past %d crash %d", top.A.PastMark(late), top.A.CrashMark(late))
	}
	if top.Compatible(late, noX) || !top.Compatible(late, withX) {
		t.Fatal("the crash mark constraint")
	}
}

// A FLUSH may be in flight across marks: the pool log below has a FLUSH
// logged after m2 that may have been submitted before m1, so W5 (in the next
// batch) may have completed before m1, and W3 and W5 may both be on the disk
// while the journal does not yet hold its commit made between m1 and m2.
//
//	p: 0 start  1 m1  2 m2  3 W3  4 FLUSH  5 W5  6 FLUSH
//	j: 0 start  1 m1  2 W c  3 FLUSH  4 m2
func TestInFlightAllowance(t *testing.T) {
	p := lwlog.NewBuilder(ss).Mark("start").Mark("m1").Mark("m2").Write(0, block('3', 1), 0).Flush().Write(1, block('5', 1), 0).Flush()
	j := lwlog.NewBuilder(ss).Mark("start").Mark("m1").Write(0, block('c', 1), 0).Flush().Mark("m2")
	build := func(o lwlog.DeviceOptions) (*lwlog.Topology, []lwlog.State, []lwlog.State) {
		dp, err := lwlog.NewDeviceWith("p", parse(t, p), "start", "", o)
		if err != nil {
			t.Fatal(err)
		}
		dj, err := lwlog.NewDeviceWith("j", parse(t, j), "start", "", o)
		if err != nil {
			t.Fatal(err)
		}
		top, err := lwlog.NewTopology(dj, dp)
		if err != nil {
			t.Fatal(err)
		}
		js, _ := lwlog.Enumerate(dj, lwlog.Options{})
		ps, _ := lwlog.Enumerate(dp, lwlog.Options{})
		return top, js, ps
	}
	found := func(top *lwlog.Topology, js, ps []lwlog.State) bool {
		pairs, err := top.Cross(js, ps, lwlog.CrossOptions{Exhaustive: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, pr := range pairs {
			a, b := js[pr.A], ps[pr.B]
			if !a.Applies(2) && b.Applies(3) && b.Applies(5) {
				return true
			}
		}
		return false
	}
	top, js, ps := build(lwlog.DeviceOptions{InFlightMarks: lwlog.DefaultInFlightMarks})
	if _, err := top.Cross(js, ps, lwlog.CrossOptions{Seed: 1, Random: 4}); err != nil {
		t.Fatalf("covering pairs: %v", err)
	}
	if !found(top, js, ps) {
		t.Fatal("pool {W3, W5} with a journal lacking its commit is not generated")
	}
	if top0, js0, ps0 := build(lwlog.DeviceOptions{}); found(top0, js0, ps0) {
		t.Fatal("without the allowance the state was generated: the test does not exercise it")
	}
	if _, err := lwlog.NewDeviceWith("p", parse(t, p), "start", "", lwlog.DeviceOptions{InFlightMarks: -1}); err == nil {
		t.Fatal("a negative allowance was accepted")
	}
}
