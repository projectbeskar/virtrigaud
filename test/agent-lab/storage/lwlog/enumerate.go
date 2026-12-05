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
	"math/rand/v2"
	"sort"
)

// State kinds.
const (
	// KindPrefix: every entry before the crash point survived.
	KindPrefix = "prefix"
	// KindNone: a crash just before a FLUSH completed, with none of the
	// volatile writes since the previous FLUSH surviving (the FUA writes
	// do).
	KindNone = "none"
	// KindDrop: as KindNone, but every volatile write survived except one.
	KindDrop = "drop"
	// KindRandom: as KindNone, but a seeded random subset of the volatile
	// writes survived.
	KindRandom = "random"
	// KindTornPrefix starts the kind of a torn state: "torn-4096" keeps a
	// 4 KiB-aligned leading part of one volatile write, every other
	// volatile write surviving.
	KindTornPrefix = "torn-"
	// KindFUANone: a crash before a FLUSH window's FUA writes all
	// completed: a leading part of them (possibly none) survived, and none of
	// the window's volatile writes.
	KindFUANone = "fua-none"
	// KindFUADrop: as KindFUANone with every volatile write but one.
	KindFUADrop = "fua-drop"
	// KindFUARandom: as KindFUANone with a seeded random subset.
	KindFUARandom = "fua-random"
	// KindInFlight: a crash while a FLUSH was in flight, with every volatile
	// write of its batch and of the next batch (which may have completed
	// meanwhile) surviving.
	KindInFlight = "in-flight"
)

// Default enumeration bounds.
const (
	// DefaultDropMax is the largest window whose single drops are all
	// enumerated.
	DefaultDropMax = 16
	// DefaultRandomSubsets is the number of seeded random subsets of a
	// larger window.
	DefaultRandomSubsets = 8
)

// DefaultTearUnits are the tear sizes: 4 KiB and 512 B.
var DefaultTearUnits = []int64{4096, 512}

// Options bounds Enumerate.
type Options struct {
	// DropMax: windows of at most DropMax volatile writes get every single
	// drop; 0 means DefaultDropMax.
	DropMax int
	// RandomSubsets is the number of seeded random subsets of a larger
	// window; 0 means DefaultRandomSubsets.
	RandomSubsets int
	// Seed seeds every random choice; each state records the seed derived
	// from it, so that a state is reproduced from (Seed, log).
	Seed uint64
	// TearUnits are the tear sizes; nil means DefaultTearUnits.
	TearUnits []int64
	// NoPrefix leaves out the prefix states.
	NoPrefix bool
}

// seedFor derives the seed of one window: a splitmix64 step over the run's
// seed, the window's entry and a salt.
func seedFor(seed uint64, entry int, salt uint64) uint64 {
	z := seed + uint64(entry)*0x9e3779b97f4a7c15 + salt*0xbf58476d1ce4e5b9 // #nosec G115 -- an index
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// Seed salts of the random choices.
const (
	saltRandom    = 1
	saltFUARandom = 2
	saltTear      = 3
)

// union returns the sorted union of a and b.
func union(a, b []int) []int {
	out := append(append([]int(nil), a...), b...)
	sort.Ints(out)
	return out
}

// without returns a without the element at i.
func without(a []int, i int) []int {
	out := append([]int(nil), a[:i]...)
	return append(out, a[i+1:]...)
}

// Enumerate returns the crash states of d, numbered in order: a prefix state
// at every crash point from Start to End; at every FLUSH, "none", every
// single drop of a window of at most DropMax volatile writes or RandomSubsets
// seeded subsets of a larger one, and one torn state per tear unit; and, for
// each leading part of the window's FUA writes short of all of them, the same
// volatile subsets (the kernel logs the volatile writes in one batch before
// the FLUSH, so their completion relative to the FUA writes is unknown).
func Enumerate(d *Device, o Options) ([]State, error) {
	if o.DropMax <= 0 {
		o.DropMax = DefaultDropMax
	}
	if o.RandomSubsets <= 0 {
		o.RandomSubsets = DefaultRandomSubsets
	}
	if o.TearUnits == nil {
		o.TearUnits = DefaultTearUnits
	}
	for _, u := range o.TearUnits {
		if u <= 0 {
			return nil, fmt.Errorf("lwlog: tear unit %d", u)
		}
	}
	var out []State
	add := func(s State) {
		s.Device, s.ID = d.Name, len(out)
		out = append(out, s)
	}
	if !o.NoPrefix {
		for c := d.Start; c <= d.End; c++ {
			add(State{Kind: KindPrefix, At: c, Upto: c})
		}
	}
	for _, e := range d.Log.Entries[d.Start+1 : d.End] {
		if e.IsFlush() {
			d.barrierStates(e.Index, o, add)
		}
	}
	return out, nil
}

// subsets adds the subset states of one window: base keeps the writes before
// upto plus keep; the volatile writes vol are chosen from.
func subsets(at, upto int, keep, vol []int, kinds [3]string, o Options, seed uint64, add func(State)) {
	n := len(vol)
	add(State{Kind: kinds[0], At: at, Upto: upto, Extra: keep, Window: n})
	switch {
	case n >= 2 && n <= o.DropMax:
		for i := range vol {
			add(State{Kind: kinds[1], At: at, Upto: upto, Extra: union(keep, without(vol, i)), Window: n})
		}
	case n > o.DropMax:
		for k := 0; k < o.RandomSubsets; k++ {
			s := seedFor(seed, at, uint64(k))                     // #nosec G115 -- a small count
			rng := rand.New(rand.NewPCG(s, s^0xda942042e4dd58b5)) // #nosec G404 -- seeded on purpose: a seed must replay the same states
			var kept []int
			for _, w := range vol {
				if rng.IntN(2) == 1 {
					kept = append(kept, w)
				}
			}
			add(State{Kind: kinds[2], At: at, Upto: upto, Extra: union(keep, kept), Window: n, Seed: s})
		}
	}
}

// barrierStates adds the states of a crash just before the FLUSH at f
// completed. With an in-flight allowance, the volatile writes of the next
// batch join the window: they completed after f was submitted, possibly
// before the crash.
func (d *Device) barrierStates(f int, o Options, add func(State)) {
	b := d.barrierBefore(f)
	fua, batch := d.writesIn(b, f)
	var next []int
	if d.inFlight > 0 {
		nf := d.End
		if i := sort.SearchInts(d.flushes, f+1); i < len(d.flushes) {
			nf = d.flushes[i]
		}
		_, next = d.writesIn(f, nf)
	}
	vol := union(batch, next)
	if len(vol) == 0 {
		return // every such state is the prefix at f
	}
	subsets(f, b, fua, vol, [3]string{KindNone, KindDrop, KindRandom}, o, seedFor(o.Seed, f, saltRandom), add)
	if len(next) > 0 {
		add(State{Kind: KindInFlight, At: f, Upto: b, Extra: union(fua, vol), Window: len(vol)})
	}
	// A crash before the window's last FUA write completed: a leading part
	// of its FUA writes (logged in completion order) with any subset of the
	// volatile writes (whose completion times the log does not tell).
	for j := range fua {
		at := b + 1
		if j > 0 {
			at = fua[j-1] + 1
		}
		subsets(at, b, append([]int(nil), fua[:j]...), vol, [3]string{KindFUANone, KindFUADrop, KindFUARandom}, o,
			seedFor(o.Seed, f, saltFUARandom+uint64(j)*16), add) // #nosec G115 -- a small count
	}
	// Tears: one write of the batch survives in part, the batch's other
	// writes whole.
	for ui, u := range o.TearUnits {
		var cands []int
		for _, w := range batch {
			if d.Log.Len(d.Log.Entries[w]) > u {
				cands = append(cands, w)
			}
		}
		if len(cands) == 0 {
			continue
		}
		s := seedFor(o.Seed, f, saltTear+uint64(ui))          // #nosec G115 -- a small count
		rng := rand.New(rand.NewPCG(s, s^0xda942042e4dd58b5)) // #nosec G404 -- seeded on purpose: a seed must replay the same tears
		w := cands[rng.IntN(len(cands))]
		units := (d.Log.Len(d.Log.Entries[w]) - 1) / u // whole units strictly inside the write
		kept := (1 + rng.Int64N(units)) * u
		rest := make([]int, 0, len(batch)-1)
		for _, v := range batch {
			if v != w {
				rest = append(rest, v)
			}
		}
		add(State{Kind: fmt.Sprintf("%s%d", KindTornPrefix, u), At: f, Upto: b, Extra: union(fua, rest),
			Torn: &Tear{Entry: w, Bytes: kept}, Window: len(batch), Seed: s})
	}
}
