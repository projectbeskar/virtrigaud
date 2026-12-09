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

package label

// Pairs returns how many distinct category pairs (C1 < C2) m's range holds.
func (m Map) Pairs() uint64 {
	if m.CatMax <= m.CatMin {
		return 0
	}
	n := uint64(m.CatMax-m.CatMin) + 1
	return n * (n - 1) / 2
}

// PairFor returns the i-th category pair of m's range (0-based, in
// lexicographic order of (C1, C2)), so that distinct indices get distinct
// pairs: the categories of the VM with index i. ok is false when i is past
// the last pair; the caller must then refuse to label (two VMs would share
// a label), never fall back to no label.
func (m Map) PairFor(i uint64) (k Key, ok bool) {
	if i >= m.Pairs() {
		return Key{}, false
	}
	for c1 := uint64(m.CatMin); c1 < uint64(m.CatMax); c1++ {
		row := uint64(m.CatMax) - c1 // pairs whose first category is c1
		if i < row {
			return Key{C1: uint16(c1), C2: uint16(c1 + 1 + i)}, true // #nosec G115 -- both within [CatMin, CatMax]
		}
		i -= row
	}
	return Key{}, false
}
