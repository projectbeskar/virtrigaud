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
)

// Pair kinds: how a pair of the cross product was chosen.
const (
	// PairAll: an exhaustive cross product.
	PairAll = "all"
	// PairCoverA: chosen so that every state of the first device appears.
	PairCoverA = "cover-a"
	// PairCoverB: chosen so that every state of the second device appears.
	PairCoverB = "cover-b"
	// PairRandom: a further seeded random valid pair.
	PairRandom = "random"
)

// Topology is two devices recorded together, with the same marks written to
// both logs while the workload was paused: a state directory device and a
// pool device.
type Topology struct {
	// A and B are the two devices.
	A, B *Device
}

// NewTopology checks that a and b carry the same marks, in the same order,
// between their start and end marks.
func NewTopology(a, b *Device) (*Topology, error) {
	if len(a.Marks) != len(b.Marks) {
		return nil, fmt.Errorf("lwlog: devices %s and %s carry %d and %d marks", a.Name, b.Name, len(a.Marks), len(b.Marks))
	}
	for k := range a.Marks {
		if a.Marks[k].Text != b.Marks[k].Text {
			return nil, fmt.Errorf("lwlog: mark %d is %q on %s and %q on %s", k, a.Marks[k].Text, a.Name, b.Marks[k].Text, b.Name)
		}
	}
	return &Topology{A: a, B: b}, nil
}

// Compatible reports whether the states sa (of A) and sb (of B) can be seen
// together after one power loss: a state past mark k on one device needs,
// on the other device, every write that was durable there when mark k was
// logged (whatever was durable on one device when mark k was written to its
// log happened before anything that surely followed mark k on the other);
// and both devices hold every write durable at the pair's crash mark (the
// power loss followed that mark on both).
func (t *Topology) Compatible(sa, sb *State) bool {
	c := t.CrashMark(sa, sb)
	ha, hb := t.A.MaxContained(sa), t.B.MaxContained(sb)
	return t.A.PastMark(sa) <= hb && t.B.PastMark(sb) <= ha && c <= ha && c <= hb
}

// CrashMark is the last mark both states' crash happened after: the later
// of their crash marks. Every mark up to it was logged before the power
// loss.
func (t *Topology) CrashMark(sa, sb *State) int {
	return max(t.A.CrashMark(sa), t.B.CrashMark(sb))
}

// Pair is one state of each device.
type Pair struct {
	// A and B are state IDs of the topology's devices.
	A int `json:"a"`
	B int `json:"b"`
	// Kind is how the pair was chosen (Pair* constants).
	Kind string `json:"kind"`
}

// CrossOptions bounds Cross.
type CrossOptions struct {
	// Exhaustive returns every compatible pair.
	Exhaustive bool
	// Random is the number of further seeded random compatible pairs added
	// to the covering pairs.
	Random int
	// Seed seeds the choices.
	Seed uint64
}

// stateMarks are a state's past mark, last fully held mark and crash mark.
type stateMarks struct{ past, held, crash int }

func marksOf(d *Device, ss []State) []stateMarks {
	out := make([]stateMarks, len(ss))
	for i := range ss {
		out[i] = stateMarks{past: d.PastMark(&ss[i]), held: d.MaxContained(&ss[i]), crash: d.CrashMark(&ss[i])}
	}
	return out
}

// Cross returns pairs of the constrained cross product of as (states of A)
// and bs (states of B). Exhaustive returns every compatible pair. Otherwise
// every state of each device appears in at least one compatible pair (its
// partner drawn at random among the compatible ones), and Random further
// compatible pairs are drawn. A state with no compatible partner is an
// error: the marks say it cannot exist with any state of the other device,
// which only a wrong log can do.
func (t *Topology) Cross(as, bs []State, o CrossOptions) ([]Pair, error) {
	ma, mb := marksOf(t.A, as), marksOf(t.B, bs)
	ok := func(i, j int) bool {
		c := max(ma[i].crash, mb[j].crash)
		return ma[i].past <= mb[j].held && mb[j].past <= ma[i].held && c <= ma[i].held && c <= mb[j].held
	}
	var out []Pair
	if o.Exhaustive {
		for i := range as {
			for j := range bs {
				if ok(i, j) {
					out = append(out, Pair{A: i, B: j, Kind: PairAll})
				}
			}
		}
		return out, nil
	}
	rng := rand.New(rand.NewPCG(o.Seed, o.Seed^0x2545f4914f6cdd1d)) // #nosec G404 -- seeded on purpose: a seed must replay the same pairs
	seen := map[[2]int]bool{}
	add := func(i, j int, kind string) {
		if !seen[[2]int{i, j}] {
			seen[[2]int{i, j}] = true
			out = append(out, Pair{A: i, B: j, Kind: kind})
		}
	}
	coveredB := make([]bool, len(bs))
	for i := range as {
		var cands []int
		for j := range bs {
			if ok(i, j) {
				cands = append(cands, j)
			}
		}
		if len(cands) == 0 {
			return nil, fmt.Errorf("lwlog: state %s/%d has no compatible state on %s", t.A.Name, i, t.B.Name)
		}
		j := cands[rng.IntN(len(cands))]
		coveredB[j] = true
		add(i, j, PairCoverA)
	}
	for j := range bs {
		if coveredB[j] {
			continue
		}
		var cands []int
		for i := range as {
			if ok(i, j) {
				cands = append(cands, i)
			}
		}
		if len(cands) == 0 {
			return nil, fmt.Errorf("lwlog: state %s/%d has no compatible state on %s", t.B.Name, j, t.A.Name)
		}
		add(cands[rng.IntN(len(cands))], j, PairCoverB)
	}
	want, maxTries := o.Random, o.Random*64
	for tries := 0; want > 0 && tries < maxTries && len(as) > 0 && len(bs) > 0; tries++ {
		i, j := rng.IntN(len(as)), rng.IntN(len(bs))
		if ok(i, j) && !seen[[2]int{i, j}] {
			add(i, j, PairRandom)
			want--
		}
	}
	return out, nil
}
